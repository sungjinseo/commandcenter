package cluster

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"commandcenter/internal/blob"
)

// LocalStores finds a store of this node by name: only the local (directory)
// side of a replicated store is exposed.
type LocalStores interface {
	Local(store string) (blob.LocalBackend, bool)
}

const (
	// headerSize carries the size of a blob PUT body.
	headerSize = "X-CC-Size"
	// headerModTime reports a blob's modification time, in Unix milliseconds.
	headerModTime = "X-CC-ModTime"
	// maxMetaBody bounds a meta object sent to a replica (blob.maxMeta).
	maxMetaBody = 16 << 20
)

// NewServer serves the internal API under /internal/v1/ for the replica
// self: every request must be signed by another replica for self. forward,
// when not nil, handles /internal/v1/forward/.
func NewServer(self string, sig *Signer, stores LocalStores, forward http.Handler) http.Handler {
	s := &server{stores: stores}
	mux := http.NewServeMux()
	const blobPath = "/internal/v1/stores/{store}/blobs/{sha}"
	const metaPath = "/internal/v1/stores/{store}/meta"
	mux.HandleFunc("PUT "+blobPath, s.putBlob)
	mux.HandleFunc("POST "+blobPath+"/touch", s.touchBlob)
	mux.HandleFunc("GET "+blobPath, s.getBlob) // and HEAD
	mux.HandleFunc("DELETE "+blobPath, s.removeBlob)
	mux.HandleFunc("GET "+metaPath, s.listMeta)
	mux.HandleFunc("PUT "+metaPath+"/{key...}", s.putMeta)
	mux.HandleFunc("GET "+metaPath+"/{key...}", s.getMeta)
	mux.HandleFunc("DELETE "+metaPath+"/{key...}", s.removeMeta)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := sig.Verify(r, time.Now(), self); err != nil {
			slog.Warn("cluster: refused an internal request", "method", r.Method, "path", r.URL.Path, "remote", r.RemoteAddr, "err", err)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if forward != nil && isForward(r) { // past the mux, which would redirect an S3 key such as a//b
			forward.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type server struct{ stores LocalStores }

// local is the store the request names; false after answering 404.
func (s *server) local(w http.ResponseWriter, r *http.Request) (blob.LocalBackend, bool) {
	lb, ok := s.stores.Local(r.PathValue("store"))
	if !ok {
		http.Error(w, "unknown store", http.StatusNotFound)
	}
	return lb, ok
}

// fail answers err with the status the client maps back to it.
func fail(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, blob.ErrInvalidID):
		code = http.StatusBadRequest
	case errors.Is(err, blob.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, blob.ErrDigestMismatch):
		code = http.StatusUnprocessableEntity
	case errors.Is(err, blob.ErrDiskFull):
		code = http.StatusInsufficientStorage
	}
	http.Error(w, err.Error(), code)
}

func (s *server) putBlob(w http.ResponseWriter, r *http.Request) {
	size, err := strconv.ParseInt(r.Header.Get(headerSize), 10, 64)
	if err != nil || size < 0 {
		http.Error(w, "missing or bad "+headerSize, http.StatusBadRequest)
		return
	}
	lb, ok := s.local(w, r)
	if !ok {
		return
	}
	if err := lb.PutVerified(r.Body, r.PathValue("sha"), size); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// touchBlob refreshes the copy here; with ?size= (signed with the query),
// a copy of another size, such as one a crash truncated, answers 404 as a
// missing one does, so that the sender replaces it.
func (s *server) touchBlob(w http.ResponseWriter, r *http.Request) {
	size := int64(-1)
	if q := r.URL.Query().Get("size"); q != "" {
		n, err := strconv.ParseInt(q, 10, 64)
		if err != nil || n < 0 {
			http.Error(w, "bad size", http.StatusBadRequest)
			return
		}
		size = n
	}
	lb, ok := s.local(w, r)
	if !ok {
		return
	}
	sha := r.PathValue("sha")
	if size >= 0 {
		info, err := lb.Stat(sha)
		switch {
		case err != nil:
			fail(w, err)
			return
		case info.Size != size:
			http.Error(w, fmt.Sprintf("the copy has %d bytes, not %d", info.Size, size), http.StatusNotFound)
			return
		}
	}
	found, err := lb.Touch(sha)
	switch {
	case err != nil:
		fail(w, err)
	case !found:
		http.Error(w, "blob not found", http.StatusNotFound)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *server) getBlob(w http.ResponseWriter, r *http.Request) {
	lb, ok := s.local(w, r)
	if !ok {
		return
	}
	sha := r.PathValue("sha")
	f, err := lb.Open(sha)
	if err != nil {
		fail(w, err)
		return
	}
	defer f.Close()
	info, err := lb.Stat(sha)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set(headerModTime, strconv.FormatInt(info.ModTime.UnixMilli(), 10))
	http.ServeContent(w, r, "", info.ModTime, f) // Range, HEAD
}

func (s *server) removeBlob(w http.ResponseWriter, r *http.Request) {
	ms, err := strconv.ParseInt(r.URL.Query().Get("olderThan"), 10, 64)
	if err != nil {
		http.Error(w, "missing or bad olderThan", http.StatusBadRequest)
		return
	}
	lb, ok := s.local(w, r)
	if !ok {
		return
	}
	removed, err := lb.RemoveIfOlder(r.PathValue("sha"), time.UnixMilli(ms))
	switch {
	case err != nil:
		fail(w, err)
	case !removed:
		http.Error(w, "blob modified after the cutoff", http.StatusConflict)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// putMeta stores the body, which must hash to the signed sha256 query.
func (s *server) putMeta(w http.ResponseWriter, r *http.Request) {
	want := r.URL.Query().Get("sha256")
	if want == "" {
		http.Error(w, "missing sha256", http.StatusBadRequest)
		return
	}
	lb, ok := s.local(w, r)
	if !ok {
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxMetaBody+1))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(data) > maxMetaBody {
		http.Error(w, "meta object too large", http.StatusRequestEntityTooLarge)
		return
	}
	if h := sha256.Sum256(data); hex.EncodeToString(h[:]) != want {
		fail(w, blob.ErrDigestMismatch)
		return
	}
	if err := lb.PutMeta(r.PathValue("key"), data); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) getMeta(w http.ResponseWriter, r *http.Request) {
	lb, ok := s.local(w, r)
	if !ok {
		return
	}
	data, err := lb.GetMeta(r.PathValue("key"))
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(data)
}

func (s *server) removeMeta(w http.ResponseWriter, r *http.Request) {
	lb, ok := s.local(w, r)
	if !ok {
		return
	}
	if err := lb.RemoveMeta(r.PathValue("key")); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// listMeta streams {"keys":[...]} as the keys are listed, so memory stays
// flat however many there are. An error after the first key aborts the
// response: the client sees a listing without its closing bracket.
func (s *server) listMeta(w http.ResponseWriter, r *http.Request) {
	lb, ok := s.local(w, r)
	if !ok {
		return
	}
	started := false
	err := lb.ListMeta(r.URL.Query().Get("prefix"), func(k string) error {
		sep := ","
		if !started {
			w.Header().Set("Content-Type", "application/json")
			sep, started = `{"keys":[`, true
		}
		q, _ := json.Marshal(k)
		_, err := io.WriteString(w, sep+string(q))
		return err
	})
	switch {
	case err != nil && !started:
		fail(w, err)
	case err != nil:
		panic(http.ErrAbortHandler)
	case !started:
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"keys":[]}`)
	default:
		io.WriteString(w, "]}")
	}
}
