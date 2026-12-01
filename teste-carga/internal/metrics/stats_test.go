package metrics

import (
	"testing"
	"time"
)

func TestSummarize(test *testing.T) {
	samples := make([]time.Duration, 0, 100)
	for index := 100; index >= 1; index-- { // fora de ordem de propósito
		samples = append(samples, time.Duration(index)*time.Millisecond)
	}
	got := Summarize(samples)
	if got.Count != 100 || got.P50 != 50*time.Millisecond || got.P99 != 99*time.Millisecond || got.Max != 100*time.Millisecond {
		test.Fatalf("resumo inesperado: %+v", got)
	}
	if got.Mean != 50500*time.Microsecond {
		test.Fatalf("média = %v, esperado 50.5ms", got.Mean)
	}
	if samples[0] != 100*time.Millisecond {
		test.Fatal("Summarize alterou a ordem da entrada")
	}
	if (Summarize(nil) != Latency{}) {
		test.Fatal("entrada vazia deve gerar Latency zero")
	}
}
