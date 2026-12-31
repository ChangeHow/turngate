package gateway

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"github.com/klauspost/compress/zstd"
)

func TestCodexCacheFieldsAcrossEncodings(t *testing.T) {
	g := benchGateway(t, "")
	env := map[string]string{"GPT_MODELS": "gpt-6.2-astra", "CODEX_ACCESS_TOKEN": "fixture"}
	g.active.Load().configured = fixtureCatalog(t, env, providers)
	body := []byte(`{"model":"gpt-6.2-astra","input":"synthetic","prompt_cache_key":"private-fixture","stream":true}`)
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	z, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	var baseline []byte
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		got, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Contains(got, []byte(`"prompt_cache_key":"private-fixture"`)) || r.Header.Get("Content-Encoding") != "" {
			t.Fatal("invalid outbound body or encoding")
		}
		if r.Header.Get("Session-Id") != "private-fixture" || r.Header.Get("Thread-Id") != "private-fixture" ||
			r.Header.Get("session_id") != "" || r.Header.Get("conversation_id") != "" {
			t.Fatal("Codex session headers do not match the body cache key")
		}
		if baseline == nil {
			baseline = got
		}
		if !bytes.Equal(got, baseline) {
			t.Fatal("Codex request changed across encodings")
		}
		const data = `data: {"type":"response.completed","response":{"usage":{"input_tokens":170132,"output_tokens":5,"input_tokens_details":{"cached_tokens":0}}}}` + "\n\n"
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}
	})
	for _, tc := range []struct {
		enc  string
		data []byte
	}{{"", body}, {"gzip", gz.Bytes()}, {"zstd", z.EncodeAll(body, nil)}} {
		r := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(tc.data))
		r.Header.Set("Authorization", "Bearer "+benchKey)
		r.Header.Set("Content-Encoding", tc.enc)
		r.Header.Set("Session-Id", "untrusted")
		r.Header.Set("Thread-Id", "untrusted")
		r.Header.Set("session_id", "untrusted")
		r.Header.Set("conversation_id", "untrusted")
		g.ServeHTTP(httptest.NewRecorder(), r)
	}
	text := diagnosticText(g)
	if !strings.Contains(text, "cached=0 cache_reported=3 cache_key_present=3 codex_session=3") || strings.Contains(text, "private-fixture") {
		t.Fatal(text)
	}
}

func TestModelsAdvertisesRequestEncodings(t *testing.T) {
	g := benchGateway(t, "")
	for _, tc := range []struct {
		path, key, want string
	}{
		{"/v1/models", benchKey, "zstd, gzip"},
		{"/v1/models", "bad", ""},
		{"/health", benchKey, ""},
		{"/missing", benchKey, ""},
	} {
		w := callGateway(g, tc.path, tc.key, "")
		if got := w.Header().Get("Accept-Encoding"); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestRequestEncodings(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"usage":{"prompt_tokens":1,"completion_tokens":2}}`)
	}))
	defer upstream.Close()
	g := benchGateway(t, upstream.URL)
	body := []byte(`{"model":"fixture","messages":[]}`)
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	compressed := encoder.EncodeAll(body, nil)
	var gz bytes.Buffer
	gzipWriter := gzip.NewWriter(&gz)
	if _, err := gzipWriter.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	corrupt := bytes.Clone(compressed)
	corrupt[len(corrupt)-1] ^= 0xff
	// Many individually small frames must still share the decoded body limit.
	smallFrame := encoder.EncodeAll(bytes.Repeat([]byte("x"), 1024), nil)
	manyFrames := bytes.Repeat(smallFrame, maxBody/1024+1)
	// A skippable frame can exceed the compressed limit without producing output.
	oversized := make([]byte, maxBody)
	copy(oversized, []byte{0x50, 0x2a, 0x4d, 0x18})
	binary.LittleEndian.PutUint32(oversized[4:], uint32(len(oversized)-8))
	oversized = append(oversized, compressed...)
	// A 64 MiB window is illegal even for a tiny frame.
	wideWindow := append([]byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x80, 0x01, 0x00, 0x00}, compressed...)
	for _, tc := range []struct {
		name, encoding string
		data           []byte
		want           int
	}{
		{"identity", "identity", body, 200},
		{"implicit identity", "", body, 200},
		{"gzip", "gzip", gz.Bytes(), 200},
		{"zstd", "zstd", compressed, 200},
		{"zstd concatenated", "zstd", append(encoder.EncodeAll(body[:10], nil), encoder.EncodeAll(body[10:], nil)...), 200},
		{"zstd corrupt checksum", "zstd", corrupt, 400},
		{"zstd truncated", "zstd", compressed[:len(compressed)-1], 400},
		{"zstd invalid", "zstd", []byte("invalid"), 400},
		{"zstd large window", "zstd", wideWindow, 400},
		{"zstd decoded limit across frames", "zstd", manyFrames, 400},
		{"zstd compressed limit", "zstd", oversized, 400},
		{"unsupported", "br", body, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls.Load()
			req := httptest.NewRequest("POST", "/v1/chat/completions", bytes.NewReader(tc.data))
			req.Header.Set("Authorization", "Bearer "+benchKey)
			req.Header.Set("Content-Encoding", tc.encoding)
			w := httptest.NewRecorder()
			g.ServeHTTP(w, req)
			g.stats.catchUp(t.Context())
			if w.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.want, w.Body.String())
			}
			change := int32(0)
			if tc.want == 200 {
				change = 1
			}
			if calls.Load() != before+change {
				t.Fatalf("unexpected upstream calls: %d", calls.Load()-before)
			}
			if got := g.stats.days[today()]["deepseek"]; got.Calls != int64(calls.Load()) || got.Bytes != int64(calls.Load())*int64(len(body)) {
				t.Fatalf("unexpected ledger counts: %+v", got)
			}
		})
	}
	t.Run("upload interrupted after complete zstd frame", func(t *testing.T) {
		before := calls.Load()
		usage := g.stats.days[today()]["deepseek"]
		reader := io.MultiReader(bytes.NewReader(compressed), iotest.ErrReader(io.ErrUnexpectedEOF))
		req := httptest.NewRequest("POST", "/v1/chat/completions", reader)
		req.Header.Set("Authorization", "Bearer "+benchKey)
		req.Header.Set("Content-Encoding", "zstd")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != 400 || calls.Load() != before || g.stats.days[today()]["deepseek"] != usage {
			t.Fatalf("status %d, dispatched %d, usage changed %t", w.Code, calls.Load()-before, g.stats.days[today()]["deepseek"] != usage)
		}
		if !strings.Contains(diagnosticText(g), "event=upload_interrupted") {
			t.Fatal("missing upload interruption")
		}
	})
}

func TestZstdDecodedLimit(t *testing.T) {
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	for _, size := range []int{maxBody, maxBody + 1} {
		payload := []byte(`{"model":"fixture","padding":"` + strings.Repeat("x", size-len(`{"model":"fixture","padding":""}`)) + `"}`)
		compressed := encoder.EncodeAll(payload, nil)
		req := httptest.NewRequest("POST", "/", bytes.NewReader(compressed))
		req.Header.Set("Content-Encoding", "zstd")
		req.Body = http.MaxBytesReader(httptest.NewRecorder(), req.Body, maxBody)
		got, err := readBody(req)
		if size == maxBody && (err != nil || len(got) != size) {
			t.Fatalf("at limit: got %d bytes, error %v", len(got), err)
		}
		if size > maxBody && err == nil {
			t.Fatal("accepted decoded body over limit")
		}
	}
}
