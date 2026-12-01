package db

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"log/slog"
	"sort"
	"strings"
)

// migrationFS embute os arquivos SQL no binário. Embutir em vez de ler do
// disco em execução faz o servidor compilado carregar o próprio schema e
// impede que ele suba com um conjunto de arquivos copiado pela metade.
//
//go:embed migrations/*.sql
var migrationFS embed.FS

// Migrate aplica todas as migrações pendentes na ordem dos nomes de
// arquivo.
//
// Cada arquivo roda na própria transação e o conjunto todo é controlado
// pela tabela schema_version, então uma migração é aplicada exatamente uma
// vez mesmo se o processo cair ou duas instâncias subirem juntas.
func Migrate(requestContext context.Context, handle *sql.DB) error {
	if failure := ensureVersionTable(requestContext, handle); failure != nil {
		return failure
	}

	applied, failure := appliedVersions(requestContext, handle)
	if failure != nil {
		return failure
	}

	files, failure := migrationFiles()
	if failure != nil {
		return failure
	}

	for _, name := range files {
		version := versionOf(name)
		if _, found := applied[version]; found {
			continue
		}

		if failure := applyMigration(requestContext, handle, name, version); failure != nil {
			return failure
		}

		slog.Info("migration applied", "version", version, "file", name)
	}

	return nil
}

// ensureVersionTable cria a tabela de controle se ela não existir.
func ensureVersionTable(requestContext context.Context, handle *sql.DB) error {
	const query = `
		CREATE TABLE IF NOT EXISTS schema_version (
			version    TEXT PRIMARY KEY,
			applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`

	if _, failure := handle.ExecContext(requestContext, query); failure != nil {
		return fmt.Errorf("create schema_version table: %w", failure)
	}
	return nil
}

// appliedVersions devolve o conjunto de migrações já registradas.
func appliedVersions(requestContext context.Context, handle *sql.DB) (map[string]struct{}, error) {
	rows, failure := handle.QueryContext(requestContext, `SELECT version FROM schema_version`)
	if failure != nil {
		return nil, fmt.Errorf("read schema_version: %w", failure)
	}
	defer rows.Close()

	applied := make(map[string]struct{})
	for rows.Next() {
		var version string
		if failure := rows.Scan(&version); failure != nil {
			return nil, fmt.Errorf("scan schema_version: %w", failure)
		}
		applied[version] = struct{}{}
	}

	// rows.Err informa uma falha que encerrou a iteração antes da hora; sem
	// essa checagem, uma leitura truncada pareceria um resultado vazio.
	if failure := rows.Err(); failure != nil {
		return nil, fmt.Errorf("iterate schema_version: %w", failure)
	}

	return applied, nil
}

// migrationFiles lista os arquivos SQL embutidos em ordem lexical, e por
// isso eles levam um prefixo numérico (0001_...).
func migrationFiles() ([]string, error) {
	entries, failure := fs.ReadDir(migrationFS, "migrations")
	if failure != nil {
		return nil, fmt.Errorf("read embedded migrations: %w", failure)
	}

	var names []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)

	return names, nil
}

// versionOf transforma "0001_initial.sql" em "0001".
func versionOf(name string) string {
	return strings.TrimSuffix(strings.SplitN(name, "_", 2)[0], ".sql")
}

// applyMigration roda um arquivo e o registra, as duas coisas numa única
// transação: se o SQL falhar no meio, a linha de versão também é desfeita
// e a migração é tentada de novo na próxima inicialização.
func applyMigration(requestContext context.Context, handle *sql.DB, name, version string) error {
	content, failure := migrationFS.ReadFile("migrations/" + name)
	if failure != nil {
		return fmt.Errorf("read migration %s: %w", name, failure)
	}

	transaction, failure := handle.BeginTx(requestContext, nil)
	if failure != nil {
		return fmt.Errorf("begin migration %s: %w", name, failure)
	}
	// Rollback não faz nada depois de um Commit bem-sucedido, então isto é
	// seguro tanto no caminho de sucesso quanto no de falha.
	defer transaction.Rollback()

	if _, failure := transaction.ExecContext(requestContext, string(content)); failure != nil {
		return fmt.Errorf("apply migration %s: %w", name, failure)
	}

	if _, failure := transaction.ExecContext(requestContext,
		`INSERT INTO schema_version (version) VALUES (?)`, version); failure != nil {
		return fmt.Errorf("record migration %s: %w", name, failure)
	}

	if failure := transaction.Commit(); failure != nil {
		return fmt.Errorf("commit migration %s: %w", name, failure)
	}

	return nil
}
