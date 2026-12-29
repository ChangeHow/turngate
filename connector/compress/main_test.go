package main

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func frame(id uint32, codec byte, data []byte) []byte {
	p := make([]byte, 9+len(data))
	binary.BigEndian.PutUint32(p, id)
	binary.BigEndian.PutUint32(p[4:], uint32(len(data)))
	p[8] = codec
	copy(p[9:], data)
	return p
}

func TestConcurrentIndependentFrames(t *testing.T) {
	var input, output bytes.Buffer
	want := make(map[uint32][]byte)
	codecs := make(map[uint32]byte)
	for i := uint32(1); i <= 24; i++ {
		// Unique inputs make accidental cross-request state visible.
		data := bytes.Repeat([]byte{byte(i), byte(i * 7), byte(i + 3)}, 2048)
		codec := byte(1 + i%2)
		want[i], codecs[i] = data, codec
		input.Write(frame(i, codec, data))
	}
	fatal := make(chan error, 1)
	if err := run(&input, &output, fatal); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-fatal:
		t.Fatal(err)
	default:
	}
	for output.Len() > 0 {
		var header [8]byte
		if _, err := io.ReadFull(&output, header[:]); err != nil {
			t.Fatal(err)
		}
		id := binary.BigEndian.Uint32(header[:4])
		size := binary.BigEndian.Uint32(header[4:])
		original, ok := want[id]
		if !ok || size == 0 || int(size) >= len(original) || int(size) > output.Len() {
			t.Fatalf("unexpected reply id=%d size=%d", id, size)
		}
		body := make([]byte, size)
		if _, err := io.ReadFull(&output, body); err != nil {
			t.Fatal(err)
		}
		var decoded []byte
		var err error
		if codecs[id] == 1 {
			var r *gzip.Reader
			r, err = gzip.NewReader(bytes.NewReader(body))
			if err == nil {
				decoded, err = io.ReadAll(r)
				_ = r.Close()
			}
		} else {
			var r *zstd.Decoder
			r, err = zstd.NewReader(nil)
			if err == nil {
				decoded, err = r.DecodeAll(body, nil)
				r.Close()
			}
		}
		if err != nil || !bytes.Equal(decoded, original) {
			t.Fatalf("id %d: decoded data mismatch: %v", id, err)
		}
		delete(want, id)
	}
	if len(want) != 0 {
		t.Fatalf("missing %d responses", len(want))
	}
}

func TestIncompressibleFrames(t *testing.T) {
	data := make([]byte, 64)
	_, _ = rand.New(rand.NewSource(1)).Read(data)
	for _, codec := range []byte{1, 2} {
		var output bytes.Buffer
		fatal := make(chan error, 1)
		if err := run(bytes.NewReader(frame(uint32(codec), codec, data)), &output, fatal); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-fatal:
			t.Fatal(err)
		default:
		}
		if output.Len() != 8 || binary.BigEndian.Uint32(output.Bytes()[:4]) != uint32(codec) ||
			binary.BigEndian.Uint32(output.Bytes()[4:]) != 0 {
			t.Fatalf("codec %d: unexpected response %x", codec, output.Bytes())
		}
	}
}

func TestBase64Attachments(t *testing.T) {
	raw := make([]byte, 768<<10)
	_, _ = rand.New(rand.NewSource(42)).Read(raw)
	input := []byte(base64.StdEncoding.EncodeToString(raw))
	for _, codec := range []byte{1, 2} {
		out, err := compress(codec, input)
		if err != nil || len(out) > len(input)*8/10 {
			t.Errorf("codec %d: Base64 %d -> %d: %v", codec, len(input), len(out), err)
		}
	}
}

func TestProcessHelper(t *testing.T) {
	if os.Getenv("COMPRESS_TEST_HELPER") == "1" {
		main()
		os.Exit(0)
	}
}

func TestProcessFramingErrors(t *testing.T) {
	tooLarge := make([]byte, 9)
	binary.BigEndian.PutUint32(tooLarge[4:], maxSize+1)
	tooLarge[8] = 1
	for _, tc := range []struct {
		name string
		data []byte
		ok   bool
	}{
		{"clean EOF", nil, true},
		{"partial header", []byte{1, 2, 3}, false},
		{"zero length", make([]byte, 9), false},
		{"oversize", tooLarge, false},
		{"bad codec", frame(1, 3, []byte{1}), false},
		{"missing body", frame(1, 1, []byte{1})[:9], false},
		{"partial body", frame(1, 2, []byte{1, 2})[:10], false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestProcessHelper$")
			cmd.Env = append(os.Environ(), "COMPRESS_TEST_HELPER=1")
			cmd.Stdin = bytes.NewReader(tc.data)
			err := cmd.Run()
			if (err == nil) != tc.ok {
				t.Fatalf("exit error = %v, want success %v", err, tc.ok)
			}
		})
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestWriteFailureReported(t *testing.T) {
	fatal := make(chan error, 1)
	err := run(bytes.NewReader(frame(1, 1, bytes.Repeat([]byte("a"), 200))), brokenWriter{}, fatal)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-fatal:
	default:
		t.Fatal("write failure was not reported")
	}
}

func TestBrokenOutputExitsWhileInputOpen(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestProcessHelper$")
	cmd.Env = append(os.Environ(), "COMPRESS_TEST_HELPER=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = writeEnd
	if err := cmd.Start(); err != nil {
		_ = readEnd.Close()
		_ = writeEnd.Close()
		t.Fatal(err)
	}
	_ = readEnd.Close()
	_ = writeEnd.Close()
	defer stdin.Close()
	if _, err := stdin.Write(frame(1, 1, bytes.Repeat([]byte("a"), 200))); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected a nonzero exit")
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatal("process did not exit on output failure")
	}
}
