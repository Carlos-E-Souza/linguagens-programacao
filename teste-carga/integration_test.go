//go:build loadtest

// Teste de integração contra um servidor real. Rode com:
//
//	make load-server   # outro terminal
//	cd teste-carga && LOAD_TEST_SERVER_URL=http://localhost:8080 LOAD_TEST_PPROF_URL=http://localhost:6060 \
//	  go test -race -tags loadtest -run TestRunAgainstServer -v .
package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRunAgainstServer(test *testing.T) {
	server := os.Getenv("LOAD_TEST_SERVER_URL")
	if server == "" {
		test.Skip("defina LOAD_TEST_SERVER_URL com o endereço do servidor")
	}
	configuration := runConfig{
		Prefix:          "cargait",
		ServerURL:       server,
		PprofURL:        os.Getenv("LOAD_TEST_PPROF_URL"),
		Users:           6,
		DirectPerUser:   1,
		GroupSizes:      []int{3, 6},
		Rate:            5,
		Duration:        2 * time.Second,
		Ramp:            200 * time.Millisecond,
		Drain:           2 * time.Second,
		Receipts:        true,
		Seed:            1,
		SampleInterval:  500 * time.Millisecond,
		OutputDirectory: test.TempDir(),
	}

	for attempt := 1; attempt <= 2; attempt++ {
		result, failure := run(context.Background(), configuration)
		if failure != nil {
			test.Fatalf("execução %d: %v", attempt, failure)
		}
		summary := result.Summary
		if summary.Sent == 0 || summary.MissingAcks != 0 || summary.MissingDeliveries != 0 || summary.Duplicates != 0 || summary.OrderViolations != 0 || len(summary.Errors) != 0 || summary.Disconnects != 0 {
			test.Fatalf("execução %d com problemas: %+v", attempt, summary)
		}
		// A segunda execução precisa reaproveitar usuários e grupos.
		if attempt == 2 && (result.Config.UsersCreated != 0 || result.Config.GroupsCreated != 0) {
			test.Fatalf("segunda execução criou %d usuários e %d grupos", result.Config.UsersCreated, result.Config.GroupsCreated)
		}
		if configuration.PprofURL != "" && (!result.PprofAvailable || len(result.Server) == 0) {
			test.Fatalf("pprof não coletado: disponível=%v amostras=%d", result.PprofAvailable, len(result.Server))
		}
		directory := filepath.Join(configuration.OutputDirectory, result.RunID)
		for _, fileName := range []string{"report.json", "report.md"} {
			if _, failure := os.Stat(filepath.Join(directory, fileName)); failure != nil {
				test.Fatalf("execução %d sem %s: %v", attempt, fileName, failure)
			}
		}
		time.Sleep(time.Second) // RunID tem resolução de segundo
	}
}
