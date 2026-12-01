package cache

import (
	"context"
	"database/sql"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
)

// ApplyConversationUpdate grava o que conversation.updated traz (nome, tipo e membros com suas posições), sem
// mexer nas não lidas nem na última mensagem, que o evento não informa. O servidor também não informa a presença
// dos membros nesse evento: quem já aparece em outra conversa mantém o indicador conhecido. Uma conversa nova
// entra com o cursor de sincronização na última sequência: o histórico anterior é buscado sob demanda por
// LoadMessages, e a sincronização só precisa recuperar o que chegar depois. Devolve se a conversa já existia.
func (localCache *Cache) ApplyConversationUpdate(requestContext context.Context, conversation api.Conversation) (existed bool, failure error) {
	failure = localCache.inTransaction(requestContext, func(transaction *sql.Tx) error {
		var exists int
		switch failure := transaction.QueryRowContext(requestContext, `SELECT 1 FROM conversations WHERE id = ?`, conversation.ID).Scan(&exists); failure {
		case nil:
			existed = true
		case sql.ErrNoRows:
		default:
			return failure
		}

		online := make(map[int64]bool)
		rows, failure := transaction.QueryContext(requestContext, `SELECT user_id, MAX(online) FROM members GROUP BY user_id`)
		if failure != nil {
			return failure
		}
		for rows.Next() {
			var userID int64
			var isOnline bool
			if failure := rows.Scan(&userID, &isOnline); failure != nil {
				rows.Close()
				return failure
			}
			online[userID] = isOnline
		}
		rows.Close()
		if failure := rows.Err(); failure != nil {
			return failure
		}

		_, failure = transaction.ExecContext(requestContext, `
			INSERT INTO conversations (id, type, name, created_by, last_sequence, unread_count, created_at, last_activity)
			VALUES (?, ?, ?, ?, ?, 0, ?, ?)
			ON CONFLICT (id) DO UPDATE SET type = excluded.type, name = excluded.name,
			  created_by = excluded.created_by,
			  last_sequence = MAX(conversations.last_sequence, excluded.last_sequence)`,
			conversation.ID, conversation.Type, conversation.Name, conversation.CreatedBy, conversation.LastSequence,
			formatTime(conversation.CreatedAt), formatTime(conversation.CreatedAt))
		if failure != nil {
			return failure
		}
		if !existed {
			if _, failure := transaction.ExecContext(requestContext, `INSERT INTO sync_cursors (conversation_id, last_sequence) VALUES (?, ?)
				ON CONFLICT (conversation_id) DO NOTHING`, conversation.ID, conversation.LastSequence); failure != nil {
				return failure
			}
		}

		if _, failure := transaction.ExecContext(requestContext, `DELETE FROM members WHERE conversation_id = ?`, conversation.ID); failure != nil {
			return failure
		}
		for _, member := range conversation.Members {
			_, failure := transaction.ExecContext(requestContext, `
				INSERT INTO members (conversation_id, user_id, username, display_name, role, last_delivered, last_read,
				  online, joined_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				conversation.ID, member.UserID, member.Username, member.DisplayName, member.Role, member.LastDelivered, member.LastRead,
				member.Online || online[member.UserID], formatTime(member.JoinedAt))
			if failure != nil {
				return failure
			}
		}
		_, failure = refreshOwnStatuses(requestContext, transaction, conversation.ID)
		return failure
	})
	return existed, wrap("atualizar conversa", failure)
}

// DeleteConversation apaga a conversa com membros, mensagens e cursor (pelas chaves estrangeiras) e tira da fila
// de envio o que ainda ia para ela: o usuário saiu ou foi removido.
func (localCache *Cache) DeleteConversation(requestContext context.Context, conversationID int64) error {
	return wrap("apagar conversa", localCache.inTransaction(requestContext, func(transaction *sql.Tx) error {
		if _, failure := transaction.ExecContext(requestContext, `DELETE FROM send_queue WHERE conversation_id = ?`, conversationID); failure != nil {
			return failure
		}
		_, failure := transaction.ExecContext(requestContext, `DELETE FROM conversations WHERE id = ?`, conversationID)
		return failure
	}))
}
