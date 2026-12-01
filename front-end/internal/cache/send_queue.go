package cache

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
)

// EnqueueSend grava, numa única transação, a mensagem com status pending e a entrada correspondente em send_queue.
// Se a mensagem já existir (nova tentativa de uma que falhou), ela volta para pending e reentra na fila.
func (localCache *Cache) EnqueueSend(requestContext context.Context, message api.Message) error {
	message.Status = api.StatusPending
	return localCache.inTransaction(requestContext, func(transaction *sql.Tx) error {
		if failure := saveMessage(requestContext, transaction, message); failure != nil {
			return failure
		}
		_, failure := transaction.ExecContext(requestContext, `
			INSERT INTO send_queue (client_id, conversation_id, body, enqueued_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (client_id) DO UPDATE SET enqueued_at = excluded.enqueued_at`,
			message.ClientID, message.ConversationID, message.Body, formatTime(time.Now()))
		return failure
	})
}

// RemoveSend tira a mensagem da fila de envio (após ACK ou erro definitivo).
func (localCache *Cache) RemoveSend(requestContext context.Context, clientID string) error {
	_, failure := localCache.database.ExecContext(requestContext, `DELETE FROM send_queue WHERE client_id = ?`, clientID)
	return wrap("remover da fila", failure)
}

// PendingSends devolve as mensagens da fila na ordem em que foram enfileiradas.
func (localCache *Cache) PendingSends(requestContext context.Context) ([]api.Message, error) {
	rows, failure := localCache.database.QueryContext(requestContext, `
		SELECT q.client_id, q.conversation_id, q.body, COALESCE(m.sender_id, 0), COALESCE(m.created_at, q.enqueued_at)
		FROM send_queue q LEFT JOIN messages m ON m.client_id = q.client_id
		ORDER BY q.enqueued_at, q.rowid`)
	if failure != nil {
		return nil, wrap("listar fila", failure)
	}
	defer rows.Close()
	var pending []api.Message
	for rows.Next() {
		var message api.Message
		var createdAt string
		if failure := rows.Scan(&message.ClientID, &message.ConversationID, &message.Body, &message.SenderID, &createdAt); failure != nil {
			return nil, wrap("ler fila", failure)
		}
		message.CreatedAt, message.Status = parseTime(createdAt), api.StatusPending
		pending = append(pending, message)
	}
	return pending, wrap("listar fila", rows.Err())
}

// AckMessage grava o id, a sequência e o horário do servidor numa mensagem enviada e muda o status para sent
// (sem rebaixar delivered/read). Devolve a mensagem atualizada; found é false se ela não existir no cache.
func (localCache *Cache) AckMessage(requestContext context.Context, clientID string, messageID, sequence int64, createdAt time.Time) (message api.Message, found bool, failure error) {
	failure = localCache.inTransaction(requestContext, func(transaction *sql.Tx) error {
		result, failure := transaction.ExecContext(requestContext, fmt.Sprintf(`
			UPDATE messages SET id = ?, sequence = ?, created_at = ?,
			  status = CASE WHEN %s > %s THEN 'sent' ELSE status END
			WHERE client_id = ?`, fmt.Sprintf(statusRank, "'sent'"), fmt.Sprintf(statusRank, "status")),
			messageID, sequence, formatTime(createdAt), clientID)
		if failure != nil {
			return failure
		}
		if affectedRows, _ := result.RowsAffected(); affectedRows == 0 {
			return nil
		}
		found = true
		var conversationID int64
		if failure := transaction.QueryRowContext(requestContext, `SELECT conversation_id FROM messages WHERE client_id = ?`, clientID).
			Scan(&conversationID); failure != nil {
			return failure
		}
		_, failure = transaction.ExecContext(requestContext, `
			UPDATE conversations SET last_sequence = MAX(last_sequence, ?), last_activity = MAX(last_activity, ?)
			WHERE id = ?`, sequence, formatTime(createdAt), conversationID)
		if failure != nil {
			return failure
		}
		// Uma confirmação de entrega pode ter chegado antes do ACK.
		_, failure = refreshOwnStatuses(requestContext, transaction, conversationID)
		return failure
	})
	if failure != nil || !found {
		return api.Message{}, found, wrap("gravar ACK", failure)
	}
	message, found, failure = localCache.GetMessage(requestContext, clientID)
	return message, found, failure
}

// GetMessage devolve uma mensagem pelo client_id. found é false se ela não existir.
func (localCache *Cache) GetMessage(requestContext context.Context, clientID string) (message api.Message, found bool, failure error) {
	var messageID, sequence sql.NullInt64
	var createdAt string
	failure = localCache.database.QueryRowContext(requestContext, `
		SELECT id, conversation_id, sequence, sender_id, client_id, body, created_at, status
		FROM messages WHERE client_id = ?`, clientID).
		Scan(&messageID, &message.ConversationID, &sequence, &message.SenderID, &message.ClientID, &message.Body, &createdAt, &message.Status)
	if errors.Is(failure, sql.ErrNoRows) {
		return api.Message{}, false, nil
	}
	if failure != nil {
		return api.Message{}, false, wrap("ler mensagem", failure)
	}
	message.ID, message.Sequence, message.CreatedAt = messageID.Int64, sequence.Int64, parseTime(createdAt)
	return message, true, nil
}
