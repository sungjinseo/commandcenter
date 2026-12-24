package s3api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Fuzz targets for the SigV4 and aws-chunked parsers, which read what anyone
// can send. None may panic, take long on one input or hold more than the
// input gives it. scripts/fuzz.sh runs them.

// quick fails an input that took more than 2 seconds: use as
// "defer quick(t, time.Now())".
func quick(t *testing.T, start time.Time) {
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("one input took %v", d)
	}
}

func FuzzParseAuthorizationHeader(f *testing.F) {
	for _, s := range []string{
		exampleAuth + "host;range;x-amz-content-sha256;x-amz-date,Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41",
		exampleAuth + "date;host;x-amz-content-sha256;x-amz-date;x-amz-storage-class,Signature=98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd",
		exampleAuth + "host;x-amz-content-sha256;x-amz-date,Signature=fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543",
		exampleAuth + "host;x-amz-content-sha256;x-amz-date,Signature=34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7",
		"AWS4-HMAC-SHA256 Credential=k////aws4_request,SignedHeaders=host,Signature=0",
		"AWS AKIAIOSFODNN7EXAMPLE:frJIUN8DYpKDtOLCwo//yllqDzg=",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, header string) {
		defer quick(t, time.Now())
		r := httptest.NewRequest("GET", "/test.txt", nil)
		r.Header.Set("X-Amz-Content-Sha256", emptySHA256)
		r.Header.Set("X-Amz-Date", "20130524T000000Z")
		s, err := parseHeader(r, header)
		if err != nil {
			return
		}
		if s.cred.date == "" || s.cred.region == "" || s.cred.service == "" {
			t.Fatalf("accepted a credential with an empty scope part: %+v", s.cred)
		}
		canonicalRequest(r, s) // what authenticate does next with the parsed names
	})
}

func FuzzParsePresignedQuery(f *testing.F) {
	const example = "X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20130524%2Fus-east-1%2Fs3%2Faws4_request" +
		"&X-Amz-Date=20130524T000000Z&X-Amz-Expires=86400&X-Amz-SignedHeaders=host" +
		"&X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404"
	f.Add(example)
	// Expiries at and past the bounds, among them ones that overflow a
	// time.Duration of seconds back into the range.
	for _, v := range []string{"0", "1", "604800", "604801", "-1", "18446744074", "9223372036854775807"} {
		f.Add(strings.Replace(example, "Expires=86400", "Expires="+v, 1))
	}
	f.Fuzz(func(t *testing.T, rawQuery string) {
		defer quick(t, time.Now())
		r := httptest.NewRequest("GET", "/test.txt", nil)
		r.URL.RawQuery = rawQuery
		s, err := parseQuery(r)
		if err != nil {
			return
		}
		if s.expires < time.Second || s.expires > maxPresign {
			t.Fatalf("accepted an expiry of %v", s.expires)
		}
		if secs, err := strconv.Atoi(r.URL.Query().Get("X-Amz-Expires")); err != nil || s.expires/time.Second != time.Duration(secs) {
			t.Fatalf("expiry %v is not the X-Amz-Expires asked for", s.expires)
		}
		if s.cred.date == "" || s.cred.region == "" || s.cred.service == "" {
			t.Fatalf("accepted a credential with an empty scope part: %+v", s.cred)
		}
		canonicalRequest(r, s)
	})
}

// chunkSizes adds up the chunk sizes an aws-chunked body announces, so that
// the fuzzer's bodies can declare the length they carry.
func chunkSizes(body []byte) (total int64) {
	for rest := string(body); ; {
		line, after, ok := strings.Cut(rest, "\r\n")
		size, _, _ := strings.Cut(line, ";")
		n, err := strconv.ParseInt(size, 16, 64)
		if !ok || err != nil || n <= 0 || n > int64(len(after)) {
			return total
		}
		total += n
		rest = strings.TrimPrefix(after[n:], "\r\n")
	}
}

// FuzzChunkedBody reads aws-chunked bodies to their end: signed chunks, or,
// with trailer, unsigned and signed chunks followed by a CRC-32 trailer.
func FuzzChunkedBody(f *testing.F) {
	// The signing context of AWS's chunked upload example (sigv4_test.go).
	at := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	cred := credential{key: exampleKey, date: "20130524", region: "us-east-1", service: "s3"}
	example := signer{key: signingKey(exampleSecret, cred), at: at, scope: cred.scope(),
		signature: "4f232c4386841ef735655705268965c44a0e4690baa4adea153f7db9fa80a0a9"}

	a := strings.Repeat("a", 66560)
	f.Add([]byte(chunk([]byte(a[:65536]), "ad80c730a21e5b8d04586a2213dd63b9a0e99e0e2307b0ade35a65485a288648")+
		chunk([]byte(a[65536:]), "0055627c9e194cb4542bae2aa5492e3c1575bbb81b612b7d234b86a503ef5497")+
		"0;chunk-signature=b6c6ea8a5354eaf15b3cb7646744f4275b71ea724fed81ceb9323e279d449df9\r\n\r\n"), false)

	data := []byte("checksum me")
	sum := "x-amz-checksum-crc32:" + crc32Of(data)
	f.Add([]byte(chunk(data, "")+"0\r\n"+sum+"\r\n\r\n"), true)
	first := example.chained("AWS4-HMAC-SHA256-PAYLOAD", example.signature, emptySHA256+"\n"+sha256Hex(string(data)))
	last := example.chained("AWS4-HMAC-SHA256-PAYLOAD", first, emptySHA256+"\n"+emptySHA256)
	trailerSig := example.chained("AWS4-HMAC-SHA256-TRAILER", last, sha256Hex(sum+"\n"))
	f.Add([]byte(chunk(data, first)+"0;chunk-signature="+last+"\r\n"+sum+"\r\nx-amz-trailer-signature:"+trailerSig+"\r\n\r\n"), true)

	f.Fuzz(func(t *testing.T, body []byte, trailer bool) {
		defer quick(t, time.Now())
		forms := []string{streamSigned}
		if trailer {
			forms = []string{streamUnsignT, streamSignedT}
		}
		sizes := chunkSizes(body)
		for _, form := range forms {
			// The length the chunks add up to, and one that is off.
			for _, declared := range []int64{sizes, sizes + 1} {
				r, err := http.NewRequest("PUT", "/b/k", strings.NewReader(string(body)))
				if err != nil {
					t.Fatal(err)
				}
				r.Header.Set("X-Amz-Decoded-Content-Length", strconv.FormatInt(declared, 10))
				if trailer {
					r.Header.Set("X-Amz-Trailer", "x-amz-checksum-crc32")
				}
				sig := example
				sig.payload = form
				b, err := newBody(r, &sig, 0)
				if err != nil {
					t.Fatal(err)
				}
				n, err := io.Copy(io.Discard, b)
				if n > int64(len(body)) {
					t.Fatalf("%s: decoded %d bytes out of %d", form, n, len(body))
				}
				if err == nil && n != declared {
					t.Fatalf("%s: accepted %d bytes, x-amz-decoded-content-length says %d", form, n, declared)
				}
			}
		}
	})
}
