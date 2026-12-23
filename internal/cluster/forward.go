package cluster

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
)

// Upload sessions (Docker chunked uploads, S3 multipart uploads) keep their
// files on the node that started them. A request of a session that reaches
// another node is forwarded to that node's internal API untouched: method,
// path, query, Host, every header and the body, streamed. The owner
// authenticates it and checks its SigV4 signature as if the client had
// called it. Only the cluster signature (which covers neither the Host nor
// the body), HeaderForwarded and HeaderClientAddr are added.

const (
	// HeaderForwarded marks a request one node forwarded to another: the
	// owner never forwards it again. A client sending it is refused.
	HeaderForwarded = "X-CC-Forwarded"
	// HeaderClientAddr carries the client's address (RemoteAddr) to the owner,
	// for its logs and IP rules.
	HeaderClientAddr = "X-CC-Client-Addr"

	// KindDocker and KindS3 are the kinds of upload sessions
	// (meta.UploadSession.Kind).
	KindDocker = "docker"
	KindS3     = "s3"

	forwardPrefix = "/internal/v1/forward/"
)

var sessionIDRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

// DockerSessionOf finds the upload session of a Docker request:
// /v2/<name>/blobs/uploads/<32 hex>.
func DockerSessionOf(r *http.Request) (kind, id string, ok bool) {
	p, found := strings.CutPrefix(r.URL.Path, "/v2/")
	if !found {
		return "", "", false
	}
	segs := strings.Split(p, "/")
	n := len(segs)
	if n < 5 || segs[n-3] != "blobs" || segs[n-2] != "uploads" || !sessionIDRE.MatchString(segs[n-1]) {
		return "", "", false
	}
	return KindDocker, segs[n-1], true
}

// S3SessionOf finds the multipart upload of an S3 request: its uploadId.
func S3SessionOf(r *http.Request) (kind, id string, ok bool) {
	id = r.URL.Query().Get("uploadId")
	if !sessionIDRE.MatchString(id) {
		return "", "", false
	}
	return KindS3, id, true
}

type forwardedKey struct{}
type targetKey struct{}

// Forwarder serves next on this node (the replica self) unless r belongs
// to a session (sessionOf) that owner says another live replica holds: then
// r goes to that replica's /internal/v1/forward/<api>/ through client's
// transport, and its response comes back as it is. owner answers false for
// no session on record, or one whose replica is gone (decommissioned, its
// node not live): next answers that the session is unknown. An owner that
// fails, or does not answer, is a 503: the client retries.
//
// A request ForwardTarget passed in is served by next whoever the owner is.
// One that carries HeaderForwarded from anywhere else is refused.
func Forwarder(api string, self string, sessionOf func(*http.Request) (kind, id string, ok bool),
	owner func(ctx context.Context, kind, id string) (Peer, bool, error), sig *Signer, client *http.Client, next http.Handler) http.Handler {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			p := pr.In.Context().Value(targetKey{}).(Peer)
			base, err := url.Parse(strings.TrimRight(p.URL, "/"))
			if err != nil {
				base = &url.URL{} // the transport fails it
			}
			esc := base.EscapedPath() + forwardPrefix + api + pr.In.URL.EscapedPath()
			out := pr.Out
			out.URL.Scheme, out.URL.Host, out.URL.RawPath = base.Scheme, base.Host, esc
			out.URL.Path, _ = url.PathUnescape(esc)
			out.URL.RawQuery = pr.In.URL.RawQuery // as sent: ReverseProxy would re-encode one it finds malformed
			out.Host = pr.In.Host                 // the one the client sent
			// ReverseProxy drops these before Rewrite; they are the client's.
			for _, k := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if v, ok := pr.In.Header[k]; ok {
					out.Header[k] = v
				}
			}
			out.Header.Set(HeaderForwarded, "1")
			out.Header.Set(HeaderClientAddr, pr.In.RemoteAddr)
			sig.Sign(out, self, p.ID)
		},
		Transport:     client.Transport,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			p := r.Context().Value(targetKey{}).(Peer)
			if r.Context().Err() == nil {
				slog.Warn("cluster: could not forward an upload session request to the replica that holds it",
					"api", api, "method", r.Method, "path", r.URL.Path, "replica", p.ID, "err", err)
			}
			unavailable(w, api, "the node that holds this upload does not answer; try again")
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(forwardedKey{}) != nil {
			next.ServeHTTP(w, r)
			return
		}
		if _, ok := r.Header[http.CanonicalHeaderKey(HeaderForwarded)]; ok {
			refuse(w, api, HeaderForwarded+" is a header between Command Center nodes")
			return
		}
		kind, id, ok := sessionOf(r)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		p, found, err := owner(r.Context(), kind, id)
		if err != nil {
			slog.Warn("cluster: could not look up the replica that holds an upload session", "api", api, "kind", kind, "id", id, "err", err)
			unavailable(w, api, "the upload's node could not be looked up; try again")
			return
		}
		if !found || p.ID == self {
			next.ServeHTTP(w, r)
			return
		}
		proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), targetKey{}, p)))
	})
}

// ForwardTarget serves /internal/v1/forward/<api>/<path> on the internal
// API (NewServer, which checked the signature): the request goes to the
// handler of api, as its client sent it to the forwarding node, from the
// client's address. That handler's Forwarder serves it here.
func ForwardTarget(apis map[string]http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, _ := strings.CutPrefix(r.URL.EscapedPath(), forwardPrefix)
		api, esc, _ := strings.Cut(rest, "/")
		h := apis[api]
		path, err := url.PathUnescape("/" + esc)
		if h == nil || err != nil || r.Header.Get(HeaderForwarded) == "" {
			http.Error(w, "unknown forward target", http.StatusNotFound)
			return
		}
		in := r.Clone(context.WithValue(r.Context(), forwardedKey{}, true))
		in.URL.Path, in.URL.RawPath = path, "/"+esc
		in.RequestURI = in.URL.RequestURI()
		if a := r.Header.Get(HeaderClientAddr); a != "" {
			in.RemoteAddr = a
		}
		for _, k := range []string{HeaderForwarded, HeaderClientAddr, headerTime, headerFrom, headerTo, headerSig} {
			in.Header.Del(k)
		}
		h.ServeHTTP(w, in)
	})
}

// isForward reports whether r is for ForwardTarget.
func isForward(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, forwardPrefix) }

// unavailable answers 503 in api's error format: the client retries.
func unavailable(w http.ResponseWriter, api, msg string) {
	apiError(w, api, http.StatusServiceUnavailable, "UNAVAILABLE", "ServiceUnavailable", msg)
}

// refuse answers 400 in api's error format.
func refuse(w http.ResponseWriter, api, msg string) {
	apiError(w, api, http.StatusBadRequest, "UNSUPPORTED", "InvalidRequest", msg)
}

// apiError answers an S3 error document on the S3 API and a registry error
// (the only sessions forwarded there are Docker's) on the public one.
func apiError(w http.ResponseWriter, api string, status int, dockerCode, s3Code, msg string) {
	w.Header().Del("Content-Length")
	if api == "s3" {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		b, _ := xml.Marshal(struct {
			XMLName struct{} `xml:"Error"`
			Code    string
			Message string
		}{Code: s3Code, Message: msg})
		w.Write(append([]byte(xml.Header), b...))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"code": dockerCode, "message": msg}}})
}
