package blob

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// S3Config describes an S3-compatible bucket (AWS S3, MinIO, Ceph RGW) that
// holds a store's blobs at <Prefix>/<sha256>. The fields are the ones the
// blob-store API takes; SecretKey is sealed in the database like the other
// stored secrets.
type S3Config struct {
	Bucket    string `json:"bucket"`
	Prefix    string `json:"prefix,omitempty"`      // key prefix, no leading or trailing slash; empty: bucket root
	Region    string `json:"region,omitempty"`      // SigV4 region; "us-east-1" when empty
	Endpoint  string `json:"endpoint,omitempty"`    // https://s3.<region>.amazonaws.com when empty; MinIO/Ceph: their URL
	PathStyle bool   `json:"pathStyle,omitempty"`   // <endpoint>/<bucket>/<key> instead of <bucket>.<endpoint host>/<key> (MinIO)
	AccessKey string `json:"accessKeyId,omitempty"` // with SecretKey; both empty: AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and AWS_SESSION_TOKEN
	SecretKey string `json:"secretAccessKey,omitempty"`
	// The names an earlier build wrote; UnmarshalJSON folds them in.
	LegacyAccessKey string `json:"accessKey,omitempty"`
	LegacySecretKey string `json:"secretKey,omitempty"`
	SSE             string `json:"sse,omitempty"` // x-amz-server-side-encryption on every upload: "AES256" or "aws:kms"; empty: none
	// Encryption is server-side encryption in Nexus's shape; Validate sets
	// SSE from it, and its kmsKeyId goes with SSE-KMS uploads.
	Encryption *S3Encryption `json:"encryption,omitempty"`
	// Failover lists buckets in other regions that hold a replica of this
	// one (the provider's cross-region replication). Reads try them in order
	// while this bucket's endpoint does not answer or answers 5xx; writes,
	// deletes and listings stay on this bucket. They share the prefix,
	// credentials and path style.
	Failover []S3Failover `json:"failover,omitempty"`
	// MaxConnections bounds the connections open to the endpoint at once
	// (Nexus's maxConnectionPoolSize): a request beyond it waits for one. 0:
	// no bound, two kept idle.
	MaxConnections int `json:"maxConnections,omitempty"`
}

// S3Encryption is an S3 store's server-side encryption.
type S3Encryption struct {
	Type     string `json:"type"`               // "s3ManagedEncryption" (SSE-S3, AES256) or "kmsManagedEncryption" (SSE-KMS)
	KMSKeyID string `json:"kmsKeyId,omitempty"` // SSE-KMS key id, ARN or alias; empty: the bucket's AWS managed key
}

// S3Failover is one replica bucket a store reads from while its primary is
// down.
type S3Failover struct {
	Region   string `json:"region"`             // empty: the primary's region
	Bucket   string `json:"bucket"`             //
	Endpoint string `json:"endpoint,omitempty"` // empty: the region's AWS endpoint
}

// sseTypes maps S3Encryption.Type to the x-amz-server-side-encryption value.
var sseTypes = map[string]string{"s3ManagedEncryption": "AES256", "kmsManagedEncryption": "aws:kms"}

var (
	s3BucketRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	s3PrefixRE = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)
	s3KMSKeyRE = regexp.MustCompile(`^[A-Za-z0-9:/_+=.,@-]+$`)
	s3RegionRE = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
	// s3AnyRegionRE is looser, as other S3 servers name their regions freely,
	// but keeps out what would change the AWS host names built from a region.
	s3AnyRegionRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// maxS3Failover is how many failover buckets a store may list.
const maxS3Failover = 5

// s3DefaultRegion is an empty region's.
const s3DefaultRegion = "us-east-1"

// Validate reports the first thing wrong with c, after trimming the slashes
// of its prefix. It does not touch the bucket.
func (c *S3Config) Validate() error {
	c.Prefix = strings.Trim(c.Prefix, "/")
	switch {
	case !s3BucketRE.MatchString(c.Bucket):
		return errors.New("bucket must be 3 to 63 lower-case letters, digits, dots or hyphens")
	case c.Prefix != "" && !s3PrefixRE.MatchString(c.Prefix):
		return errors.New("prefix may hold letters, digits, slashes, dots, underscores and hyphens")
	case c.Region != "" && !s3AnyRegionRE.MatchString(c.Region):
		return errors.New("region may hold letters, digits, dots, underscores and hyphens, at most 64")
	case c.SSE != "" && c.SSE != "AES256" && c.SSE != "aws:kms":
		return errors.New(`sse must be "AES256", "aws:kms" or empty`)
	case (c.AccessKey == "") != (c.SecretKey == ""):
		return errors.New("accessKey and secretKey go together (leave both empty for the AWS_* environment)")
	case len(c.Failover) > maxS3Failover:
		return fmt.Errorf("failover lists at most %d buckets", maxS3Failover)
	case c.MaxConnections < 0:
		return errors.New("maxConnections must not be negative")
	}
	if err := validEndpoint(c.Endpoint); err != nil {
		return errors.New("endpoint " + err.Error())
	}
	if e := c.Encryption; e != nil {
		sse := sseTypes[e.Type]
		switch {
		case sse == "":
			return errors.New(`encryption.type must be "s3ManagedEncryption" or "kmsManagedEncryption"`)
		case c.SSE != "" && c.SSE != sse:
			return fmt.Errorf("sse %q and encryption.type %q disagree", c.SSE, e.Type)
		case e.KMSKeyID != "" && sse != "aws:kms":
			return errors.New("encryption.kmsKeyId goes with kmsManagedEncryption")
		case e.KMSKeyID != "" && (len(e.KMSKeyID) > 2048 || !s3KMSKeyRE.MatchString(e.KMSKeyID)):
			return errors.New("encryption.kmsKeyId must be a KMS key id, ARN or alias")
		}
		c.SSE = sse
	}
	for i, f := range c.Failover {
		switch {
		case !s3BucketRE.MatchString(f.Bucket):
			return fmt.Errorf("failover[%d].bucket must be 3 to 63 lower-case letters, digits, dots or hyphens", i)
		case f.Region != "" && !s3RegionRE.MatchString(f.Region):
			return fmt.Errorf("failover[%d].region must be a region name such as eu-west-1", i)
		}
		if err := validEndpoint(f.Endpoint); err != nil {
			return fmt.Errorf("failover[%d].endpoint %v", i, err)
		}
	}
	return nil
}

// validEndpoint checks an S3 endpoint; empty is the region's AWS endpoint.
func validEndpoint(ep string) error {
	if ep == "" {
		return nil
	}
	u, err := url.Parse(ep)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.User != nil {
		return errors.New("must be an http(s) URL with a host and nothing after the path")
	}
	return nil
}

// s3PartSize is the largest object sent as one PUT; a larger one goes up in
// multipart parts of this size (a test lowers it).
var s3PartSize int64 = 64 << 20

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// s3 is the backend for one bucket and prefix.
type s3 struct {
	cfg                           S3Config
	accessKey, secretKey, session string
	creds                         *s3CredSource // an AWS role's temporary keys, in place of those three
	base                          *url.URL      // scheme://host, with /<bucket> for path style
	client                        *http.Client
	now                           func() time.Time
	failover                      []*s3 // replicas open and stat read from while this one is unavailable
}

// OpenS3 opens a store whose blobs live in the bucket cfg describes;
// root/tmp holds its uploads in progress and Docker sessions, as for Open.
func OpenS3(root string, cfg S3Config) (*Store, error) {
	be, err := openS3Bucket(cfg)
	if err != nil {
		return nil, err
	}
	l := &s3Live{}
	l.cur.Store(be)
	return open(root, l)
}

// openS3Bucket is the backend for cfg with its failover buckets.
func openS3Bucket(cfg S3Config) (*s3, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	be, err := newS3(cfg)
	if err != nil {
		return nil, err
	}
	for _, f := range cfg.Failover {
		fc := cfg
		fc.Bucket, fc.Endpoint, fc.Failover = f.Bucket, f.Endpoint, nil
		if f.Region != "" {
			fc.Region = f.Region
		}
		fb, err := newS3(fc)
		if err != nil {
			return nil, err
		}
		be.failover = append(be.failover, fb)
	}
	return be, nil
}

// s3Live is an S3 store's backend: the bucket's as its settings are now.
// SetS3 replaces it; what holds the old one (a request on its way, an open
// file, a multipart upload) finishes with it.
type s3Live struct{ cur atomic.Pointer[s3] }

func (l *s3Live) put(tmp string, sums Sums) error       { return l.cur.Load().put(tmp, sums) }
func (l *s3Live) open(sha string) (File, error)         { return l.cur.Load().open(sha) }
func (l *s3Live) stat(sha string) (Info, error)         { return l.cur.Load().stat(sha) }
func (l *s3Live) remove(sha string) error               { return l.cur.Load().remove(sha) }
func (l *s3Live) check() error                          { return l.cur.Load().check() }
func (l *s3Live) putMeta(key string, data []byte) error { return l.cur.Load().putMeta(key, data) }
func (l *s3Live) getMeta(key string) ([]byte, error)    { return l.cur.Load().getMeta(key) }
func (l *s3Live) removeMeta(key string) error           { return l.cur.Load().removeMeta(key) }
func (l *s3Live) walk(fn func(sha string, size int64, modTime time.Time) error) error {
	return l.cur.Load().walk(fn)
}
func (l *s3Live) listMeta(prefix string, fn func(key string) error) error {
	return l.cur.Load().listMeta(prefix, fn)
}

// S3 returns an S3 store's configuration; ok is false for any other.
func (s *Store) S3() (cfg S3Config, ok bool) {
	l, ok := s.be.(*s3Live)
	if !ok {
		return S3Config{}, false
	}
	return l.cur.Load().cfg, true
}

// SameConnection reports whether c and o reach their bucket the same way:
// the settings SetS3 changes.
func (c S3Config) SameConnection(o S3Config) bool {
	return c.AccessKey == o.AccessKey && c.SecretKey == o.SecretKey && c.Endpoint == o.Endpoint && c.PathStyle == o.PathStyle &&
		c.MaxConnections == o.MaxConnections && cmp.Or(c.Region, s3DefaultRegion) == cmp.Or(o.Region, s3DefaultRegion)
}

// CheckS3 is Check for the settings cfg, without opening a store.
func CheckS3(cfg S3Config) error {
	be, err := openS3Bucket(cfg)
	if err != nil {
		return err
	}
	defer be.closeIdle()
	return be.check()
}

// SetS3 replaces an S3 store's credentials, endpoint, region, path style and
// connection bound (rotated keys, a moved endpoint); its bucket and prefix
// stay. The caller checked cfg (CheckS3) and stored it. A group holding the
// store as a member uses the new settings too.
func (s *Store) SetS3(cfg S3Config) error {
	l, ok := s.be.(*s3Live)
	if !ok {
		return errors.New("not an S3 blob store")
	}
	be, err := openS3Bucket(cfg)
	if err != nil {
		return err
	}
	if cur := l.cur.Load().cfg; be.cfg.Bucket != cur.Bucket || be.cfg.Prefix != cur.Prefix {
		return errors.New("an S3 store's bucket and prefix cannot change")
	}
	l.cur.Swap(be).closeIdle()
	return nil
}

func (s *s3) closeIdle() {
	s.client.CloseIdleConnections()
	for _, f := range s.failover {
		f.client.CloseIdleConnections()
	}
}

// newS3 is the backend for the bucket of cfg, which passed Validate.
func newS3(cfg S3Config) (*s3, error) {
	if cfg.Region == "" {
		cfg.Region = s3DefaultRegion
	}
	be := &s3{cfg: cfg, accessKey: cfg.AccessKey, secretKey: cfg.SecretKey, now: time.Now}
	if be.accessKey == "" {
		be.accessKey, be.secretKey, be.session = os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY"), os.Getenv("AWS_SESSION_TOKEN")
		if be.accessKey == "" || be.secretKey == "" {
			if be.creds = ambientS3Creds(cfg, be.now); be.creds == nil {
				return nil, errors.New("no S3 credentials: set accessKey and secretKey, or AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or run with an AWS role (IRSA, Pod Identity, an instance profile)")
			}
		}
	}
	u := cfg.endpointURL()
	if cfg.PathStyle {
		u.Path += "/" + cfg.Bucket
	} else {
		u.Host = cfg.Bucket + "." + u.Host
	}
	be.base = u
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 30 * time.Second
	tr.DisableCompression = true // a gateway that gzips would hide the object's size
	if n := cfg.MaxConnections; n > 0 {
		tr.MaxConnsPerHost, tr.MaxIdleConnsPerHost = n, n
	}
	// S3 never redirects a well-formed request; a 301 names the right
	// endpoint, which do reports, and following one off the host would
	// relay another server's reply as the object.
	be.client = &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return be, nil
}

// endpointURL is the endpoint c targets in one spelling: the region's AWS
// endpoint for an empty one, scheme and host lower-cased, a default port
// and a trailing slash dropped. c must have passed Validate.
func (c S3Config) endpointURL() *url.URL {
	region := cmp.Or(c.Region, s3DefaultRegion)
	ep := c.Endpoint
	if ep == "" {
		ep = "https://s3." + region + ".amazonaws.com"
	}
	u, _ := url.Parse(ep)
	u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	if p := u.Port(); (u.Scheme == "http" && p == "80") || (u.Scheme == "https" && p == "443") {
		u.Host = strings.TrimSuffix(u.Host, ":"+p)
	}
	u.Path, u.RawPath = strings.TrimSuffix(u.Path, "/"), ""
	return u
}

// Location names the object namespace c targets, endpoint/bucket/prefix
// with the endpoint in one spelling, so two configurations of one bucket
// and prefix compare equal however the endpoint is written.
func (c S3Config) Location() string {
	return c.endpointURL().String() + "/" + c.Bucket + "/" + strings.Trim(c.Prefix, "/")
}

func (s *s3) key(sha string) string {
	if s.cfg.Prefix == "" {
		return sha
	}
	return s.cfg.Prefix + "/" + sha
}

// request builds a signed request for key ("" is the bucket) with query q,
// headers hdr and a body of the given size whose SHA-256 is payloadHash.
func (s *s3) request(method, key string, q url.Values, hdr map[string]string, body io.Reader, size int64, payloadHash string) (*http.Request, error) {
	u := *s.base
	u.Path += "/" + key
	u.RawQuery = canonicalQuery(q)
	if size == 0 {
		body = http.NoBody // a nil-length body would go chunked, which S3 refuses
	}
	r, err := http.NewRequestWithContext(context.Background(), method, u.String(), body)
	if err != nil {
		return nil, err
	}
	r.ContentLength = size
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	access, secret, session := s.accessKey, s.secretKey, s.session
	if s.creds != nil {
		c, err := s.creds.get()
		if err != nil {
			return nil, fmt.Errorf("S3 credentials: %w", err)
		}
		access, secret, session = c.access, c.secret, c.session
	}
	SignV4(r, access, secret, session, s.cfg.Region, payloadHash, s.now())
	return r, nil
}

// sse is the server-side encryption headers for uploads, if configured.
func (s *s3) sse() map[string]string {
	if s.cfg.SSE == "" {
		return nil
	}
	h := map[string]string{"x-amz-server-side-encryption": s.cfg.SSE}
	if e := s.cfg.Encryption; e != nil && e.KMSKeyID != "" && s.cfg.SSE == "aws:kms" {
		h["x-amz-server-side-encryption-aws-kms-key-id"] = e.KMSKeyID
	}
	return h
}

// unavailable marks an error a failover bucket may answer instead: the
// endpoint did not answer, or answered 5xx.
type unavailable struct{ error }

func (e unavailable) Unwrap() error { return e.error }

func isUnavailable(err error) bool {
	var u unavailable
	return errors.As(err, &u)
}

// withFailover runs fn on s and, while that fails as unavailable, on each
// failover bucket in turn; with none answering it returns s's error.
func withFailover[T any](s *s3, fn func(*s3) (T, error)) (T, error) {
	v, err := fn(s)
	if !isUnavailable(err) {
		return v, err
	}
	for _, f := range s.failover {
		if fv, ferr := fn(f); ferr == nil {
			return fv, nil
		}
	}
	return v, err
}

// do sends r and returns the response when its status is one of ok, else
// an error naming the status and S3's message. A 404 is ErrNotFound; a full
// store (507, MinIO) is ErrDiskFull; no answer or another 5xx is unavailable.
func (s *s3) do(r *http.Request, ok ...int) (*http.Response, error) {
	resp, err := s.client.Do(r)
	if err != nil {
		return nil, unavailable{fmt.Errorf("s3 %s %s: %w", r.Method, r.URL.Path, err)}
	}
	for _, c := range ok {
		if resp.StatusCode == c {
			return resp, nil
		}
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	err = fmt.Errorf("s3 %s %s: %s: %s", r.Method, r.URL.Path, resp.Status, strings.TrimSpace(string(msg)))
	switch resp.StatusCode {
	case http.StatusNotFound:
		return nil, fmt.Errorf("%w: %v", ErrNotFound, err)
	case http.StatusInsufficientStorage:
		return nil, fmt.Errorf("%w: %v", ErrDiskFull, err)
	}
	if resp.StatusCode >= 500 {
		return nil, unavailable{err}
	}
	return nil, err
}

// put uploads the spooled file: one PUT up to s3PartSize, multipart above.
// An existing copy is overwritten, which refreshes its LastModified for GC's
// age guard the way the directory backend touches a file.
func (s *s3) put(tmp string, sums Sums) error {
	defer os.Remove(tmp)
	f, err := os.Open(tmp)
	if err != nil {
		return err
	}
	defer f.Close()
	key := s.key(sums.SHA256)
	if sums.Size <= s3PartSize {
		r, err := s.request(http.MethodPut, key, nil, s.sse(), f, sums.Size, sums.SHA256)
		if err != nil {
			return err
		}
		resp, err := s.do(r, http.StatusOK)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}
	return s.putMultipart(f, key, sums.Size)
}

func (s *s3) putMultipart(f *os.File, key string, size int64) (err error) {
	var init struct {
		UploadID string `xml:"UploadId"`
	}
	r, err := s.request(http.MethodPost, key, url.Values{"uploads": {""}}, s.sse(), nil, 0, emptySHA256)
	if err != nil {
		return err
	}
	if err := s.doXML(r, &init); err != nil {
		return err
	}
	id := init.UploadID
	defer func() {
		if err != nil { // best effort: an abandoned upload is billed until aborted
			if r, e := s.request(http.MethodDelete, key, url.Values{"uploadId": {id}}, nil, nil, 0, emptySHA256); e == nil {
				if resp, e := s.do(r, http.StatusNoContent); e == nil {
					resp.Body.Close()
				}
			}
		}
	}()
	type part struct {
		XMLName xml.Name `xml:"Part"`
		Number  int      `xml:"PartNumber"`
		ETag    string   `xml:"ETag"`
	}
	var parts []part
	for off := int64(0); off < size; off += s3PartSize {
		n := min(s3PartSize, size-off)
		h := sha256.New()
		if _, err := io.Copy(h, io.NewSectionReader(f, off, n)); err != nil {
			return err
		}
		q := url.Values{"partNumber": {strconv.Itoa(len(parts) + 1)}, "uploadId": {id}}
		r, err := s.request(http.MethodPut, key, q, nil, io.NewSectionReader(f, off, n), n, hex.EncodeToString(h.Sum(nil)))
		if err != nil {
			return err
		}
		resp, err := s.do(r, http.StatusOK)
		if err != nil {
			return err
		}
		resp.Body.Close()
		parts = append(parts, part{Number: len(parts) + 1, ETag: resp.Header.Get("ETag")})
	}
	body, err := xml.Marshal(struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Parts   []part
	}{Parts: parts})
	if err != nil {
		return err
	}
	sum := sha256.Sum256(body)
	r, err = s.request(http.MethodPost, key, url.Values{"uploadId": {id}}, nil, bytes.NewReader(body), int64(len(body)), hex.EncodeToString(sum[:]))
	if err != nil {
		return err
	}
	// S3 may answer 200 and still fail, with an <Error> document.
	var done struct {
		XMLName xml.Name
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if err := s.doXML(r, &done); err != nil {
		return err
	}
	if done.XMLName.Local == "Error" {
		return fmt.Errorf("s3 complete multipart upload %s: %s: %s", key, done.Code, done.Message)
	}
	return nil
}

// doXML sends r, expects 200 and decodes the XML body into v.
func (s *s3) doXML(r *http.Request, v any) error {
	resp, err := s.do(r, http.StatusOK)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(v); err != nil {
		return fmt.Errorf("s3 %s %s: decode response: %w", r.Method, r.URL.Path, err)
	}
	return nil
}

// get starts a GET of key from offset from, to offset to inclusive (-1: the
// end), and returns the body and the object's total size.
func (s *s3) get(key string, from, to int64) (io.ReadCloser, int64, error) {
	var hdr map[string]string
	if from > 0 || to >= 0 {
		rng := "bytes=" + strconv.FormatInt(from, 10) + "-"
		if to >= 0 {
			rng += strconv.FormatInt(to, 10)
		}
		hdr = map[string]string{"Range": rng}
	}
	r, err := s.request(http.MethodGet, key, nil, hdr, nil, 0, emptySHA256)
	if err != nil {
		return nil, 0, err
	}
	resp, err := s.do(r, http.StatusOK, http.StatusPartialContent)
	if err != nil {
		return nil, 0, err
	}
	size := resp.ContentLength
	if size < 0 && resp.StatusCode == http.StatusOK { // chunked: the size is unknown, and so is a clean end
		resp.Body.Close()
		return nil, 0, fmt.Errorf("s3 GET %s: no Content-Length", key)
	}
	if resp.StatusCode == http.StatusPartialContent {
		// Content-Range: bytes from-to/size
		_, total, ok := strings.Cut(resp.Header.Get("Content-Range"), "/")
		if size, err = strconv.ParseInt(total, 10, 64); !ok || err != nil {
			resp.Body.Close()
			return nil, 0, fmt.Errorf("s3 GET %s: bad Content-Range %q", key, resp.Header.Get("Content-Range"))
		}
	} else if from > 0 {
		resp.Body.Close()
		return nil, 0, fmt.Errorf("s3 GET %s: the server ignored the Range header", key)
	}
	return resp.Body, size, nil
}

func (s *s3) open(sha string) (File, error) {
	return withFailover(s, func(b *s3) (File, error) { return b.openOne(sha) })
}

// openOne opens the object in this bucket; the file's later Range GETs go
// to the same bucket.
func (s *s3) openOne(sha string) (File, error) {
	body, size, err := s.get(s.key(sha), 0, -1)
	if err != nil {
		return nil, err
	}
	return &s3File{s: s, key: s.key(sha), size: size, body: body}, nil
}

func (s *s3) stat(sha string) (Info, error) {
	return withFailover(s, func(b *s3) (Info, error) { return b.statOne(sha) })
}

func (s *s3) statOne(sha string) (Info, error) {
	r, err := s.request(http.MethodHead, s.key(sha), nil, nil, nil, 0, emptySHA256)
	if err != nil {
		return Info{}, err
	}
	resp, err := s.do(r, http.StatusOK)
	if err != nil {
		return Info{}, err
	}
	resp.Body.Close()
	if resp.ContentLength < 0 {
		return Info{}, fmt.Errorf("s3 HEAD %s: no Content-Length", sha)
	}
	mod, _ := http.ParseTime(resp.Header.Get("Last-Modified"))
	return Info{Size: resp.ContentLength, ModTime: mod}, nil
}

func (s *s3) remove(sha string) error {
	r, err := s.request(http.MethodDelete, s.key(sha), nil, nil, nil, 0, emptySHA256)
	if err != nil {
		return err
	}
	resp, err := s.do(r, http.StatusNoContent, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// list is one ListObjectsV2 page under the prefix.
func (s *s3) list(maxKeys int, token string) (*s3Listing, error) {
	return s.listPrefix(s.key(""), maxKeys, token)
}

// listPrefix is one ListObjectsV2 page of the keys starting with prefix.
func (s *s3) listPrefix(prefix string, maxKeys int, token string) (*s3Listing, error) {
	q := url.Values{"list-type": {"2"}, "max-keys": {strconv.Itoa(maxKeys)}}
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	if token != "" {
		q.Set("continuation-token", token)
	}
	r, err := s.request(http.MethodGet, "", q, nil, nil, 0, emptySHA256)
	if err != nil {
		return nil, err
	}
	var page s3Listing
	if err := s.doXML(r, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

type s3Listing struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string    `xml:"Key"`
		LastModified time.Time `xml:"LastModified"`
		Size         int64     `xml:"Size"`
	} `xml:"Contents"`
}

func (s *s3) walk(fn func(sha string, size int64, modTime time.Time) error) error {
	token := ""
	for {
		page, err := s.list(1000, token)
		if err != nil {
			return err
		}
		for _, o := range page.Contents {
			sha := strings.TrimPrefix(o.Key, s.key(""))
			if !validSHA(sha) {
				continue
			}
			if err := fn(sha, o.Size, o.LastModified); err != nil {
				return err
			}
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return nil
		}
		token = page.NextContinuationToken
	}
}

// metaKey is the object that holds meta object key: <prefix>/meta/<key>.
// walk skips it, since what follows the prefix is no SHA-256.
func (s *s3) metaKey(key string) string { return s.key("meta/" + key) }

func (s *s3) putMeta(key string, data []byte) error {
	sum := sha256.Sum256(data)
	r, err := s.request(http.MethodPut, s.metaKey(key), nil, s.sse(), bytes.NewReader(data), int64(len(data)), hex.EncodeToString(sum[:]))
	if err != nil {
		return err
	}
	resp, err := s.do(r, http.StatusOK)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// getMeta reads from a failover bucket too while this one is unavailable.
func (s *s3) getMeta(key string) ([]byte, error) {
	return withFailover(s, func(b *s3) ([]byte, error) {
		body, _, err := b.get(b.metaKey(key), 0, -1)
		if err != nil {
			return nil, err
		}
		defer body.Close()
		return io.ReadAll(io.LimitReader(body, maxMeta))
	})
}

func (s *s3) listMeta(prefix string, fn func(string) error) error {
	base := s.metaKey("")
	token := ""
	for {
		page, err := s.listPrefix(base+prefix, 1000, token)
		if err != nil {
			return err
		}
		for _, o := range page.Contents {
			if k, ok := strings.CutPrefix(o.Key, base); ok && strings.HasPrefix(k, prefix) {
				if err := fn(k); err != nil {
					return err
				}
			}
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return nil
		}
		token = page.NextContinuationToken
	}
}

func (s *s3) removeMeta(key string) error {
	r, err := s.request(http.MethodDelete, s.metaKey(key), nil, nil, nil, 0, emptySHA256)
	if err != nil {
		return err
	}
	resp, err := s.do(r, http.StatusNoContent, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (s *s3) check() error {
	_, err := s.list(1, "")
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("bucket %q not found, or the credentials may not list it", s.cfg.Bucket)
	}
	return err
}

func (dir) check() error { return nil }

// Check confirms the backend is reachable with the store's credentials (an
// S3 bucket that lists); a directory store always passes.
func (s *Store) Check() error { return s.be.check() }

// s3File reads an object with one GET stream that follows sequential reads;
// a Seek elsewhere closes it and the next Read opens a Range GET from there,
// and ReadAt is a Range GET of its own.
type s3File struct {
	s         ranger // the S3, Azure or GCS backend
	key       string
	size, off int64
	body      io.ReadCloser // positioned at off, or nil
}

func (f *s3File) Read(p []byte) (int, error) {
	if f.off >= f.size {
		return 0, io.EOF
	}
	if f.body == nil {
		body, _, err := f.s.get(f.key, f.off, -1)
		if err != nil {
			return 0, err
		}
		f.body = body
	}
	n, err := f.body.Read(p)
	f.off += int64(n)
	if err == io.EOF && f.off < f.size { // the stream ended short: not a clean end
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (f *s3File) Seek(offset int64, whence int) (int64, error) {
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = f.off + offset
	case io.SeekEnd:
		abs = f.size + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if abs < 0 {
		return 0, errors.New("negative position")
	}
	if abs != f.off {
		f.dropBody()
		f.off = abs
	}
	return abs, nil
}

func (f *s3File) ReadAt(p []byte, off int64) (int, error) {
	if off >= f.size || len(p) == 0 {
		return 0, io.EOF
	}
	end := min(off+int64(len(p)), f.size)
	body, _, err := f.s.get(f.key, off, end-1)
	if err != nil {
		return 0, err
	}
	defer body.Close()
	n, err := io.ReadFull(body, p[:end-off])
	if err == nil && n < len(p) {
		err = io.EOF
	}
	return n, err
}

func (f *s3File) dropBody() {
	if f.body != nil {
		f.body.Close()
		f.body = nil
	}
}

func (f *s3File) Close() error { f.dropBody(); return nil }

// SignV4 signs r in place for S3 with AWS Signature Version 4 (the
// Authorization header, with x-amz-date, x-amz-content-sha256 and, with a
// session token, x-amz-security-token). It signs the host, every x-amz-*
// header and Range when present. payloadHash is the hex SHA-256 of the body.
func SignV4(r *http.Request, accessKey, secretKey, sessionToken, region, payloadHash string, now time.Time) {
	amzDate := now.UTC().Format("20060102T150405Z")
	date := amzDate[:8]
	r.Header.Set("x-amz-date", amzDate)
	r.Header.Set("x-amz-content-sha256", payloadHash)
	if sessionToken != "" {
		r.Header.Set("x-amz-security-token", sessionToken)
	}
	host := r.Host
	if host == "" {
		host = r.URL.Host
	}
	headers := map[string]string{"host": host}
	for k, v := range r.Header {
		if lk := strings.ToLower(k); strings.HasPrefix(lk, "x-amz-") || lk == "range" {
			headers[lk] = strings.TrimSpace(v[0])
		}
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canon strings.Builder
	for _, k := range names {
		canon.WriteString(k + ":" + headers[k] + "\n")
	}
	signed := strings.Join(names, ";")
	canonical := strings.Join([]string{r.Method, uriEncode(r.URL.Path, true), canonicalQuery(r.URL.Query()),
		canon.String(), signed, payloadHash}, "\n")
	scope := date + "/" + region + "/s3/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hexSHA256([]byte(canonical))
	k := []byte("AWS4" + secretKey)
	for _, p := range []string{date, region, "s3", "aws4_request"} {
		k = hmacSHA256(k, p)
	}
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+accessKey+"/"+scope+
		", SignedHeaders="+signed+", Signature="+hex.EncodeToString(hmacSHA256(k, toSign)))
}

func hmacSHA256(key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return m.Sum(nil)
}

func hexSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// canonicalQuery is SigV4's query string: keys and values URI-encoded and
// sorted. It is also what the requests carry, so both sides agree.
func canonicalQuery(q url.Values) string {
	var parts []string
	for k, vs := range q {
		for _, v := range vs {
			parts = append(parts, uriEncode(k, false)+"="+uriEncode(v, false))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, "&")
}

// uriEncode is SigV4's URI encoding: unreserved characters stay, every other
// byte is %XX in upper case, and with keepSlash a path's slashes stay too.
func uriEncode(s string, keepSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '_', c == '.', c == '~',
			keepSlash && c == '/':
			b.WriteByte(c)
		default:
			b.WriteString("%" + strings.ToUpper(hex.EncodeToString([]byte{c})))
		}
	}
	return b.String()
}

// UnmarshalJSON accepts the key names of the first build (accessKey,
// secretKey) beside the current ones (accessKeyId, secretAccessKey).
func (c *S3Config) UnmarshalJSON(b []byte) error {
	type plain S3Config
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	if p.AccessKey == "" {
		p.AccessKey = p.LegacyAccessKey
	}
	if p.SecretKey == "" {
		p.SecretKey = p.LegacySecretKey
	}
	p.LegacyAccessKey, p.LegacySecretKey = "", ""
	*c = S3Config(p)
	return nil
}
