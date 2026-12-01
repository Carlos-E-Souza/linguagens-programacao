// Pacote report grava o resultado de uma execução em report.json (dados
// brutos) e report.md (resumo legível em português).
package report

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/teste-carga/internal/metrics"
	"github.com/Carlos-E-Souza/linguagens-programacao/teste-carga/internal/profiler"
)

// timelineWindow agrega a linha do tempo no relatório em Markdown.
const timelineWindow = 5

// Config é a configuração usada na execução, como aparece no relatório.
type Config struct {
	Prefix              string        `json:"prefix"`
	UsersCreated        int           `json:"users_created"`
	GroupsCreated       int           `json:"groups_created"`
	ServerURL           string        `json:"server_url"`
	Users               int           `json:"users"`
	DirectConversations int           `json:"direct_conversations"`
	Groups              int           `json:"groups"`
	GroupSizes          []int         `json:"group_sizes"`
	Rate                float64       `json:"rate"`
	Duration            time.Duration `json:"duration_ns"`
	Ramp                time.Duration `json:"ramp_ns"`
	Drain               time.Duration `json:"drain_ns"`
	Receipts            bool          `json:"receipts"`
	Seed                int64         `json:"seed"`
}

// Result é tudo o que uma execução produziu.
type Result struct {
	RunID          string            `json:"run_id"`
	StartedAt      time.Time         `json:"started_at"`
	Config         Config            `json:"config"`
	Summary        metrics.Summary   `json:"summary"`
	Server         []profiler.Sample `json:"server"`
	PprofAvailable bool              `json:"pprof_available"`
	Interrupted    bool              `json:"interrupted"`
	ProfileFiles   []string          `json:"profile_files"`
}

// Write grava report.json e report.md em dir (que já deve existir).
func Write(directory string, result Result) error {
	data, failure := json.MarshalIndent(result, "", "  ")
	if failure != nil {
		return failure
	}
	if failure := os.WriteFile(filepath.Join(directory, "report.json"), data, 0o644); failure != nil {
		return failure
	}
	return os.WriteFile(filepath.Join(directory, "report.md"), []byte(Markdown(result)), 0o644)
}

func formatMilliseconds(duration time.Duration) string {
	return fmt.Sprintf("%.1f", float64(duration)/float64(time.Millisecond))
}

func percent(part, total int) string {
	if total == 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(part)/float64(total))
}

func formatMebibytes(bytes uint64) string {
	return fmt.Sprintf("%.1f MiB", float64(bytes)/(1<<20))
}

// Markdown monta o relatório legível.
func Markdown(result Result) string {
	var builder strings.Builder
	config, summary := result.Config, result.Summary
	line := func(format string, args ...any) { fmt.Fprintf(&builder, format+"\n", args...) }

	line("# Relatório de teste de carga — %s", result.RunID)
	line("")
	if result.Interrupted {
		line("> **Execução interrompida:** a carga foi cancelada antes do fim e a drenagem foi pulada; mensagens recentes aparecem como sem ACK ou perdidas.")
		line("")
	}
	line("- Início: %s", result.StartedAt.Format("2006-01-02 15:04:05 MST"))
	line("- Servidor: %s", config.ServerURL)
	line("- Usuários: %d (prefixo `%s`) · conversas diretas: %d · grupos: %d %v", config.Users, config.Prefix, config.DirectConversations, config.Groups, config.GroupSizes)
	reuse := "reaproveitados"
	if config.UsersCreated > 0 || config.GroupsCreated > 0 {
		reuse = fmt.Sprintf("%d usuários e %d grupos criados nesta execução", config.UsersCreated, config.GroupsCreated)
	}
	line("- Usuários e grupos: %s", reuse)
	line("- Taxa: %.2f msg/s por usuário · duração %s · rampa %s · drenagem %s · recibos %v · semente %d",
		config.Rate, config.Duration, config.Ramp, config.Drain, config.Receipts, config.Seed)
	line("")

	line("## Resumo")
	line("")
	throughput := "—"
	if config.Duration > 0 {
		throughput = fmt.Sprintf("%.1f msg/s", float64(summary.Sent)/config.Duration.Seconds())
	}
	line("| Métrica | Valor |")
	line("|---|---|")
	line("| Mensagens enviadas | %d |", summary.Sent)
	line("| Confirmadas (ACK) | %d (%s) |", summary.Acked, percent(summary.Acked, summary.Sent))
	line("| Sem ACK | %d |", summary.MissingAcks)
	line("| Vazão média de envio | %s |", throughput)
	line("| Entregas esperadas | %d |", summary.ExpectedDeliveries)
	line("| Entregas realizadas | %d |", summary.Delivered)
	line("| Taxa de entrega | %s |", percent(summary.Delivered, summary.ExpectedDeliveries))
	line("| Entregas perdidas | %d |", summary.MissingDeliveries)
	line("| Duplicatas | %d |", summary.Duplicates)
	line("| Violações de ordem | %d |", summary.OrderViolations)
	line("| Desconexões | %d |", summary.Disconnects)
	line("")

	line("## Latência")
	line("")
	line("Valores em ms. ACK: envio → `message.ack`. Entrega: envio → `message.new` no destinatário.")
	line("")
	line("| Medida | n | p50 | p90 | p95 | p99 | máx |")
	line("|---|---|---|---|---|---|---|")
	for _, row := range []struct {
		name    string
		latency metrics.Latency
	}{{"ACK", summary.Ack}, {"Entrega (direta)", summary.DeliveryDirect}, {"Entrega (grupo)", summary.DeliveryGroup}} {
		line("| %s | %d | %s | %s | %s | %s | %s |", row.name, row.latency.Count, formatMilliseconds(row.latency.P50), formatMilliseconds(row.latency.P90), formatMilliseconds(row.latency.P95), formatMilliseconds(row.latency.P99), formatMilliseconds(row.latency.Max))
	}
	line("")

	line("## Erros e status")
	line("")
	writeCounts(&builder, "Erros", summary.Errors)
	writeCounts(&builder, "`message.status` recebidos", summary.Statuses)

	line("## Servidor (pprof)")
	line("")
	if !result.PprofAvailable {
		line("pprof indisponível: suba o servidor com `DEV_MODE=true` e `PPROF_ADDRESS` (ver `make load-server`).")
	} else {
		if len(result.Server) > 0 {
			minGoroutines, maxGoroutines := result.Server[0].Goroutines, result.Server[0].Goroutines
			var maxAlloc, maxInuse uint64
			for _, sample := range result.Server {
				minGoroutines, maxGoroutines = min(minGoroutines, sample.Goroutines), max(maxGoroutines, sample.Goroutines)
				maxAlloc, maxInuse = max(maxAlloc, sample.HeapAllocBytes), max(maxInuse, sample.HeapInuseBytes)
			}
			line("| Métrica | Valor |")
			line("|---|---|")
			line("| Amostras | %d |", len(result.Server))
			line("| Goroutines (mín / máx) | %d / %d |", minGoroutines, maxGoroutines)
			line("| Heap alocado máx | %s |", formatMebibytes(maxAlloc))
			line("| Heap em uso máx | %s |", formatMebibytes(maxInuse))
			line("")
		}
		for _, fileName := range result.ProfileFiles {
			line("- `%s` — `go tool pprof -top %s`", fileName, fileName)
		}
	}
	line("")

	line("## Linha do tempo")
	line("")
	line("| Janela | Enviadas | Confirmadas | Entregues |")
	line("|---|---|---|---|")
	var windows []metrics.Bucket
	for _, bucket := range summary.Timeline {
		window := bucket.Second / timelineWindow
		for len(windows) <= window {
			windows = append(windows, metrics.Bucket{Second: len(windows) * timelineWindow})
		}
		windows[window].Sent += bucket.Sent
		windows[window].Acked += bucket.Acked
		windows[window].Delivered += bucket.Delivered
	}
	for _, window := range windows {
		line("| %d–%d s | %d | %d | %d |", window.Second, window.Second+timelineWindow, window.Sent, window.Acked, window.Delivered)
	}
	return builder.String()
}

func writeCounts(builder *strings.Builder, title string, counts map[string]int) {
	fmt.Fprintf(builder, "**%s:** ", title)
	if len(counts) == 0 {
		builder.WriteString("nenhum\n\n")
		return
	}
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("`%s` %d", key, counts[key]))
	}
	builder.WriteString(strings.Join(parts, " · ") + "\n\n")
}
