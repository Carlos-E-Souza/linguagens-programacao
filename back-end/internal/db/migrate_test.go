package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// newTestDB abre um banco descartável no diretório temporário do próprio
// teste. t.TempDir() é removido automaticamente ao fim do teste, então
// todo teste começa com o schema vazio.
func newTestDB(test *testing.T) *sql.DB {
	test.Helper()

	path := filepath.Join(test.TempDir(), "test.db")
	handle, failure := Open(context.Background(), path)
	if failure != nil {
		test.Fatalf("Open() failed: %v", failure)
	}
	test.Cleanup(func() { handle.Close() })

	return handle
}

// TestMigrateCreatesSchema confere que a migração de fato cria as tabelas
// de que o resto do servidor depende.
func TestMigrateCreatesSchema(test *testing.T) {
	requestContext := context.Background()
	handle := newTestDB(test)

	if failure := Migrate(requestContext, handle); failure != nil {
		test.Fatalf("Migrate() failed: %v", failure)
	}

	want := []string{"users", "conversations", "conversation_members", "messages", "schema_version"}
	for _, table := range want {
		var name string
		failure := handle.QueryRowContext(requestContext,
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&name)
		if failure != nil {
			test.Errorf("table %q missing after migration: %v", table, failure)
		}
	}
}

// TestMigrateIsIdempotent é a propriedade que importa em produção:
// reiniciar o servidor não pode tentar recriar tabelas existentes, o que
// falharia com "table already exists".
func TestMigrateIsIdempotent(test *testing.T) {
	requestContext := context.Background()
	handle := newTestDB(test)

	if failure := Migrate(requestContext, handle); failure != nil {
		test.Fatalf("first Migrate() failed: %v", failure)
	}
	if failure := Migrate(requestContext, handle); failure != nil {
		test.Fatalf("second Migrate() failed (not idempotent): %v", failure)
	}

	var count int
	if failure := handle.QueryRowContext(requestContext,
		`SELECT COUNT(*) FROM schema_version`).Scan(&count); failure != nil {
		test.Fatalf("count schema_version: %v", failure)
	}
	if got, want := count, 1; got != want {
		test.Errorf("schema_version rows: got %d, want %d", got, want)
	}
}

// TestOpenEnablesForeignKeys protege o pragma: sem ele, as cláusulas
// REFERENCES do schema seriam decorativas e daria para inserir uma
// mensagem numa conversa que não existe.
func TestOpenEnablesForeignKeys(test *testing.T) {
	requestContext := context.Background()
	handle := newTestDB(test)

	if failure := Migrate(requestContext, handle); failure != nil {
		test.Fatalf("Migrate() failed: %v", failure)
	}

	_, failure := handle.ExecContext(requestContext, `
		INSERT INTO messages (conversation_id, sequence, sender_id, client_id, body, created_at)
		VALUES (999, 1, 999, 'client-1', 'orphan', CURRENT_TIMESTAMP)`)
	if failure == nil {
		test.Fatal("expected a foreign key violation, but the insert succeeded")
	}
}

// TestOpenEnablesWAL confere o modo de journal, já que voltar em silêncio
// ao padrão reintroduziria o bloqueio entre leitores e escritores sob
// carga.
func TestOpenEnablesWAL(test *testing.T) {
	handle := newTestDB(test)

	var mode string
	if failure := handle.QueryRow(`PRAGMA journal_mode`).Scan(&mode); failure != nil {
		test.Fatalf("read journal_mode: %v", failure)
	}
	if got, want := mode, "wal"; got != want {
		test.Errorf("journal_mode: got %q, want %q", got, want)
	}
}

// TestMigrationFilesAreOrdered documenta o contrato de nomes: a ordem
// lexical dos arquivos embutidos é a ordem em que são aplicados.
func TestMigrationFilesAreOrdered(test *testing.T) {
	files, failure := migrationFiles()
	if failure != nil {
		test.Fatalf("migrationFiles() failed: %v", failure)
	}
	if len(files) == 0 {
		test.Fatal("no embedded migration files found")
	}

	for index := 1; index < len(files); index++ {
		if files[index-1] >= files[index] {
			test.Errorf("migrations not sorted: %q before %q", files[index-1], files[index])
		}
	}
}
