package cache

import (
	"context"
	"database/sql"
	"errors"
)

// SaveDraft guarda o texto da conversa. Texto vazio apaga o rascunho.
func (localCache *Cache) SaveDraft(requestContext context.Context, conversationID int64, body string) error {
	if body == "" {
		_, failure := localCache.database.ExecContext(requestContext, `DELETE FROM drafts WHERE conversation_id = ?`, conversationID)
		return wrap("apagar rascunho", failure)
	}
	_, failure := localCache.database.ExecContext(requestContext, `INSERT INTO drafts (conversation_id, body) VALUES (?, ?)
		ON CONFLICT (conversation_id) DO UPDATE SET body = excluded.body`, conversationID, body)
	return wrap("salvar rascunho", failure)
}

// LoadDraft devolve o texto salvo ou uma string vazia se a conversa não tem rascunho.
func (localCache *Cache) LoadDraft(requestContext context.Context, conversationID int64) (string, error) {
	var body string
	failure := localCache.database.QueryRowContext(requestContext, `SELECT body FROM drafts WHERE conversation_id = ?`, conversationID).Scan(&body)
	if errors.Is(failure, sql.ErrNoRows) {
		return "", nil
	}
	return body, wrap("ler rascunho", failure)
}
