package beccodec

import "testing"

func BenchmarkDecodeLog(b *testing.B) {
	data := representativeLog(b)
	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	for b.Loop() {
		if _, err := DecodeLog(data); err != nil {
			b.Fatal(err)
		}
	}
}
