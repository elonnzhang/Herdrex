package jsonapi

import (
	"bufio"
	"bytes"
	"fmt"
	"testing"
)

func BenchmarkReadLine(b *testing.B) {
	for _, n := range []int{256, 4096, 1 << 20, 10 << 20} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			data := append(bytes.Repeat([]byte{'x'}, n), '\n')
			input := bytes.NewReader(data)
			r := bufio.NewReader(input)
			b.ReportAllocs()
			b.SetBytes(int64(n))
			for b.Loop() {
				input.Reset(data)
				r.Reset(input)
				line, err := readLine(r, "pane.read")
				if err != nil || len(line) != len(data) {
					b.Fatalf("read %d bytes: %v", len(line), err)
				}
			}
		})
	}
}
