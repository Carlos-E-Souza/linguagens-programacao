package report

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/teste-carga/internal/metrics"
	"github.com/Carlos-E-Souza/linguagens-programacao/teste-carga/internal/profiler"
)

func sampleResult() Result {
	latency := time.Millisecond
	return Result{
		RunID:     "20261125-100000",
		StartedAt: time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC),
		Config: Config{
			Prefix: "carga", UsersCreated: 0, GroupsCreated: 0,
			ServerURL: "http://localhost:8080", Users: 100, DirectConversations: 300, Groups: 6,
			GroupSizes: []int{5, 5, 10, 10, 20, 50}, Rate: 1, Duration: 10 * time.Second,
			Ramp: time.Second, Drain: time.Second, Receipts: true, Seed: 1,
		},
		Summary: metrics.Summary{
			Sent: 1000, Acked: 1000, ExpectedDeliveries: 3000, Delivered: 3000,
			Ack:            metrics.Latency{Count: 1000, P50: 2 * latency, P90: 4 * latency, P95: 5 * latency, P99: 9 * latency, Max: 20 * latency, Mean: 3 * latency},
			DeliveryDirect: metrics.Latency{Count: 1500, P50: 3 * latency, P99: 12500 * time.Microsecond, Max: 30 * latency},
			DeliveryGroup:  metrics.Latency{Count: 1500, P50: 4 * latency, P99: 15 * latency, Max: 40 * latency},
			Errors:         map[string]int{"not_member": 2},
			Statuses:       map[string]int{"read": 10, "delivered": 12},
			Timeline: []metrics.Bucket{
				{Second: 0, Sent: 100, Acked: 99, Delivered: 300},
				{Second: 6, Sent: 100, Acked: 100, Delivered: 300},
			},
		},
		Server: []profiler.Sample{
			{Elapsed: time.Second, Goroutines: 220, HeapAllocBytes: 8 << 20, HeapInuseBytes: 10 << 20},
			{Elapsed: 2 * time.Second, Goroutines: 240, HeapAllocBytes: 12 << 20, HeapInuseBytes: 14 << 20},
		},
		PprofAvailable: true,
		ProfileFiles:   []string{"cpu.pprof", "heap.pprof"},
	}
}

func TestMarkdownSections(test *testing.T) {
	markdown := Markdown(sampleResult())
	titles := []string{
		"# Relatório de teste de carga — 20261125-100000",
		"## Resumo",
		"## Latência",
		"## Erros e status",
		"## Servidor (pprof)",
		"## Linha do tempo",
	}
	position := -1
	for _, title := range titles {
		index := strings.Index(markdown, title)
		if index < 0 || index < position {
			test.Fatalf("título %q ausente ou fora de ordem\n%s", title, markdown)
		}
		position = index
	}
	for _, want := range []string{
		"p99", "100.0%", "100.0 msg/s", "12.5", "Entrega (direta)", "Entrega (grupo)",
		"not_member", "240", "12.0 MiB", "go tool pprof -top cpu.pprof", "reaproveitados",
	} {
		if !strings.Contains(markdown, want) {
			test.Fatalf("relatório sem %q\n%s", want, markdown)
		}
	}
	// segundos 0 e 6 caem nas janelas 0–5 s e 5–10 s
	if !strings.Contains(markdown, "| 0–5 s | 100 | 99 | 300 |") || !strings.Contains(markdown, "| 5–10 s | 100 | 100 | 300 |") {
		test.Fatalf("linha do tempo inesperada\n%s", markdown)
	}
}

func TestMarkdownNoPprof(test *testing.T) {
	result := sampleResult()
	result.PprofAvailable, result.Server, result.ProfileFiles = false, nil, nil
	if markdown := Markdown(result); !strings.Contains(markdown, "pprof indisponível") {
		test.Fatalf("faltou aviso de pprof\n%s", markdown)
	}
}

func TestMarkdownZeroDivision(test *testing.T) {
	markdown := Markdown(Result{RunID: "x"})
	if strings.Contains(markdown, "NaN") || strings.Contains(markdown, "Inf") {
		test.Fatalf("divisão por zero no relatório\n%s", markdown)
	}
}

func TestWriteFiles(test *testing.T) {
	directory := test.TempDir()
	want := sampleResult()
	if failure := Write(directory, want); failure != nil {
		test.Fatalf("Write: %v", failure)
	}
	data, failure := os.ReadFile(filepath.Join(directory, "report.json"))
	if failure != nil {
		test.Fatal(failure)
	}
	var got Result
	if failure := json.Unmarshal(data, &got); failure != nil {
		test.Fatalf("report.json inválido: %v", failure)
	}
	if !reflect.DeepEqual(got, want) {
		test.Fatalf("round-trip diferente:\n%+v\n%+v", got, want)
	}
	if _, failure := os.Stat(filepath.Join(directory, "report.md")); failure != nil {
		test.Fatalf("report.md ausente: %v", failure)
	}
}

func TestMarkdownInterrupted(test *testing.T) {
	result := sampleResult()
	result.Interrupted = true
	if markdown := Markdown(result); !strings.Contains(markdown, "Execução interrompida") {
		test.Fatalf("faltou aviso de interrupção\n%s", markdown)
	}
	if markdown := Markdown(sampleResult()); strings.Contains(markdown, "Execução interrompida") {
		test.Fatal("aviso de interrupção em execução completa")
	}
}
