package cache

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
)

// execer é o que *sql.DB e *sql.Tx têm em comum para os comandos deste arquivo.
type execer interface {
	ExecContext(requestContext context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(requestContext context.Context, query string, args ...any) *sql.Row
}

// sessionUser é o usuário dono do cache, lido da sessão salva. Sem sessão, os comandos que dependem dele não
// alteram nada (comparações com NULL são falsas).
const sessionUser = `(SELECT user_id FROM session WHERE id = 1)`

// Receipts é a posição que todos os outros membros já alcançaram em uma conversa: até Delivered todos receberam
// e até Read todos leram. Zero significa que nenhuma mensagem chegou a esse ponto.
type Receipts struct {
	Delivered int64
	Read      int64
}

// ApplyReceipt grava a confirmação de entrega ou leitura de um membro (as posições nunca voltam) e recalcula o
// status das mensagens do dono do cache. Ler implica ter recebido. Devolve a posição comum aos outros membros.
func (localCache *Cache) ApplyReceipt(requestContext context.Context, conversationID, userID, upTo int64, status string) (Receipts, error) {
	var receipts Receipts
	failure := localCache.inTransaction(requestContext, func(transaction *sql.Tx) error {
		query := `UPDATE members SET last_delivered = MAX(last_delivered, ?) WHERE conversation_id = ? AND user_id = ?`
		if status == api.StatusRead {
			query = `UPDATE members SET last_delivered = MAX(last_delivered, ?1), last_read = MAX(last_read, ?1)
				WHERE conversation_id = ?2 AND user_id = ?3`
		}
		if _, failure := transaction.ExecContext(requestContext, query, upTo, conversationID, userID); failure != nil {
			return failure
		}
		var failure error
		receipts, failure = refreshOwnStatuses(requestContext, transaction, conversationID)
		return failure
	})
	return receipts, failure
}

// refreshOwnStatuses promove as mensagens do dono do cache para delivered/read conforme as posições dos outros
// membros: em grupos, só quando todos confirmaram. O status nunca regride e failed/pending não mudam.
func refreshOwnStatuses(requestContext context.Context, database execer, conversationID int64) (Receipts, error) {
	var delivered, read sql.NullInt64
	failure := database.QueryRowContext(requestContext, `SELECT MIN(last_delivered), MIN(last_read) FROM members
		WHERE conversation_id = ? AND user_id != `+sessionUser, conversationID).Scan(&delivered, &read)
	if failure != nil {
		return Receipts{}, failure
	}
	receipts := Receipts{Delivered: delivered.Int64, Read: read.Int64}
	if !delivered.Valid {
		return receipts, nil // ninguém além do dono do cache
	}
	if _, failure := database.ExecContext(requestContext, `UPDATE messages SET status = 'read'
		WHERE conversation_id = ? AND sender_id = `+sessionUser+` AND sequence <= ? AND status IN ('sent', 'delivered')`,
		conversationID, receipts.Read); failure != nil {
		return Receipts{}, failure
	}
	if _, failure := database.ExecContext(requestContext, `UPDATE messages SET status = 'delivered'
		WHERE conversation_id = ? AND sender_id = `+sessionUser+` AND sequence <= ? AND status = 'sent'`,
		conversationID, receipts.Delivered); failure != nil {
		return Receipts{}, failure
	}
	return receipts, nil
}

// MarkRead registra que o usuário leu a conversa até upTo e recalcula as não lidas: mensagens de outros com
// sequência maior que a última lida.
func (localCache *Cache) MarkRead(requestContext context.Context, conversationID, userID, upTo int64) error {
	return localCache.inTransaction(requestContext, func(transaction *sql.Tx) error {
		if _, failure := transaction.ExecContext(requestContext, `UPDATE members SET last_delivered = MAX(last_delivered, ?1),
			last_read = MAX(last_read, ?1) WHERE conversation_id = ?2 AND user_id = ?3`,
			upTo, conversationID, userID); failure != nil {
			return failure
		}
		_, failure := transaction.ExecContext(requestContext, `UPDATE conversations SET unread_count = (
			SELECT COUNT(*) FROM messages m WHERE m.conversation_id = conversations.id AND m.sender_id != ?1
			  AND m.sequence > MAX(?2, COALESCE((SELECT last_read FROM members
			    WHERE conversation_id = conversations.id AND user_id = ?1), 0)))
			WHERE id = ?3`, userID, upTo, conversationID)
		return failure
	})
}

// SaveReceived grava mensagens recebidas do servidor e soma às não lidas as que são de outros membros e ainda
// não estavam no cache, tudo na mesma transação (a mesma mensagem pode chegar ao vivo e pelo REST ao mesmo tempo).
// Devolve quantas eram novas.
func (localCache *Cache) SaveReceived(requestContext context.Context, messages []api.Message, userID int64) (int, error) {
	fresh := 0
	failure := localCache.inTransaction(requestContext, func(transaction *sql.Tx) error {
		fresh = 0
		touched := make(map[int64]bool)
		for _, message := range messages {
			var exists int
			failure := transaction.QueryRowContext(requestContext, `SELECT 1 FROM messages WHERE conversation_id = ? AND sequence = ?`,
				message.ConversationID, message.Sequence).Scan(&exists)
			known := failure == nil
			if failure != nil && !errors.Is(failure, sql.ErrNoRows) {
				return failure
			}
			if failure := saveMessage(requestContext, transaction, message); failure != nil {
				return failure
			}
			touched[message.ConversationID] = true
			if known {
				continue
			}
			fresh++
			if message.SenderID != userID {
				if _, failure := transaction.ExecContext(requestContext, `UPDATE conversations SET unread_count = unread_count + 1
					WHERE id = ?`, message.ConversationID); failure != nil {
					return failure
				}
			}
		}
		for conversationID := range touched {
			if _, failure := refreshOwnStatuses(requestContext, transaction, conversationID); failure != nil {
				return failure
			}
		}
		return nil
	})
	return fresh, wrap("salvar mensagens recebidas", failure)
}

// SetPresence atualiza o indicador online do usuário em todas as conversas.
func (localCache *Cache) SetPresence(requestContext context.Context, userID int64, online bool) error {
	localCache.changeMutex.Lock()
	defer localCache.changeMutex.Unlock()
	_, failure := localCache.database.ExecContext(requestContext, `UPDATE members SET online = ? WHERE user_id = ?`, online, userID)
	if failure != nil {
		return wrap("atualizar presença", failure)
	}
	localCache.revision++
	return nil
}
