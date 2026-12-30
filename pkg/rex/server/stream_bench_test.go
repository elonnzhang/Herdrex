package server

import (
	"fmt"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

// Exercise the terminal producer with an attached reader that keeps up.
// Leave WebSocket I/O out to isolate the ring and its wakeups.
func BenchmarkStreamBuffer(b *testing.B) {
	for _, size := range []int{32, 4096, termstream.MaxFrame} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			rs := newResumableStream(New(), [16]byte{}, 1, "principal", "client", "session")
			defer rs.streamCancel()
			sess := &connSession{}
			rs.active = sess
			data := make([]byte, size)
			data[0] = '!'
			b.SetBytes(int64(size))
			b.ReportAllocs()
			var chunk []byte
			for b.Loop() {
				if err := rs.send(b.Context(), data); err != nil {
					b.Fatal(err)
				}
				rs.mu.Lock()
				chunk = rs.ring.readChunk(chunk, sess.cursor, termstream.MaxFrame)
				if len(chunk) != size || chunk[0] != '!' {
					b.Fatal("corrupt frame")
				}
				sess.cursor += uint64(len(chunk))
				rs.wakeLocked()
				rs.mu.Unlock()
			}
		})
	}
}
