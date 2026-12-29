package main

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"math/bits"
	"os"
	"sync"

	"github.com/klauspost/compress/zstd"
)

const maxSize = 32 << 20

func compress(codec byte, input []byte) ([]byte, error) {
	switch codec {
	case 1:
		data, err := gzipBytes(input, 3)
		// Go may store Base64 as uncompressed blocks. On legacy Hosts
		// Huffman-only coding still saves about a quarter of those bytes.
		if err == nil && len(data) > len(input)*9/10 {
			if alt, err := gzipBytes(input, gzip.HuffmanOnly); err == nil && len(alt) < len(data) {
				return alt, nil
			}
		}
		return data, err
	case 2:
		// A larger match table pays off for long, varied source files, but
		// costs several MiB even for a short prompt.
		level := zstd.SpeedFastest
		if len(input) >= 128<<10 {
			level = zstd.SpeedBetterCompression
		}
		return zstdBytes(input, level)
	default:
		return nil, errors.New("invalid codec")
	}
}

func zstdBytes(input []byte, level zstd.EncoderLevel) ([]byte, error) {
	// Fit a power-of-two history window to this request. A fixed small
	// window misses repeated tool results far apart in the same body.
	window := 1 << bits.Len(uint(max(len(input), zstd.MinWindowSize)-1))
	w, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(level),
		zstd.WithWindowSize(window), zstd.WithLowerEncoderMem(true),
		zstd.WithAllLitEntropyCompression(true), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer w.Close()
	return w.EncodeAll(input, make([]byte, 0, w.MaxEncodedSize(len(input)))), nil
}

func gzipBytes(input []byte, level int) ([]byte, error) {
	var output bytes.Buffer
	w, err := gzip.NewWriterLevel(&output, level)
	if err != nil {
		return nil, err
	}
	if _, err = w.Write(input); err != nil {
		return nil, err
	}
	if err = w.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func writeAll(w io.Writer, p []byte) error {
	if len(p) == 0 {
		return nil
	}
	n, err := w.Write(p)
	if err != nil {
		return err
	}
	if n != len(p) {
		return io.ErrShortWrite
	}
	return nil
}

// fatal reports worker failures independently of a potentially blocked input read.
func run(in io.Reader, out io.Writer, fatal chan<- error) error {
	slots := make(chan struct{}, 4)
	var workers sync.WaitGroup
	var outputMu sync.Mutex
	defer workers.Wait()
	for {
		slots <- struct{}{}
		var header [9]byte
		_, err := io.ReadFull(in, header[:])
		if err != nil {
			<-slots
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		id := binary.BigEndian.Uint32(header[:4])
		size := binary.BigEndian.Uint32(header[4:8])
		codec := header[8]
		if size == 0 || size > maxSize || (codec != 1 && codec != 2) {
			<-slots
			return errors.New("invalid frame")
		}
		input := make([]byte, int(size))
		if _, err := io.ReadFull(in, input); err != nil {
			<-slots
			return err
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer func() { <-slots }()
			output, err := compress(codec, input)
			if err == nil {
				if len(output) >= len(input) {
					output = nil
				}
				var reply [8]byte
				binary.BigEndian.PutUint32(reply[:4], id)
				binary.BigEndian.PutUint32(reply[4:], uint32(len(output)))
				outputMu.Lock()
				err = writeAll(out, reply[:])
				if err == nil {
					err = writeAll(out, output)
				}
				outputMu.Unlock()
			}
			if err != nil {
				select {
				case fatal <- err:
				default:
				}
			}
		}()
	}
}

func main() {
	fatal := make(chan error, 1)
	done := make(chan error, 1)
	go func() { done <- run(os.Stdin, os.Stdout, fatal) }()
	select {
	case err := <-done:
		if err != nil {
			os.Exit(1)
		}
		// A worker failure may have raced with completion.
		select {
		case <-fatal:
			os.Exit(1)
		default:
		}
	case <-fatal:
		os.Exit(1)
	}
}
