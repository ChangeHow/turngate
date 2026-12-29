package main

import (
	"bytes"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func BenchmarkZstdLevels(b *testing.B) {
	// Use the same in-memory inputs as the cross-process benchmark. Node
	// runs once per workload, outside the measured part of each sub-benchmark.
	const generate = `import { payload } from '../../bench/workload.mjs';
		process.stdout.write(payload(1477544, process.argv[1]));`
	for _, kind := range []string{"code", "stdlib", "binary", "history"} {
		input, err := exec.Command("node", "--input-type=module", "-e", generate, kind).Output()
		if err != nil {
			b.Fatalf("generate %s: %v", kind, err)
		}
		for _, level := range []zstd.EncoderLevel{
			zstd.SpeedFastest, zstd.SpeedDefault, zstd.SpeedBetterCompression,
			zstd.SpeedBestCompression, zstd.SpeedUltraCompression,
		} {
			b.Run(kind+"/"+level.String(), func(b *testing.B) {
				b.SetBytes(int64(len(input)))
				b.ReportAllocs()
				var times []time.Duration
				var frame []byte
				for b.Loop() {
					start := time.Now()
					frame, err = zstdBytes(input, level)
					if err != nil {
						b.Fatal(err)
					}
					times = append(times, time.Since(start))
				}
				slices.Sort(times)
				b.ReportMetric(float64(times[(len(times)-1)/2].Nanoseconds())/1e6, "ms/p50")
				b.ReportMetric(float64(len(frame)), "bytes/frame")
				decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxSize))
				if err != nil {
					b.Fatal(err)
				}
				defer decoder.Close()
				decoded, err := decoder.DecodeAll(frame, nil)
				if err != nil || !bytes.Equal(input, decoded) {
					b.Fatalf("invalid frame: %v", err)
				}
			})
		}
	}
}
