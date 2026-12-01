package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/models"
)

// messageColumns é a projeção comum a todas as consultas de mensagem.
const messageColumns = `
	id, conversation_id, sequence, sender_id, client_id, body, created_at`

// InsertMessages grava um lote de mensagens numa transação.
//
// ON CONFLICT DO NOTHING mira (sender_id, client_id): um cliente que
// reenvia depois de reconectar pode chegar ao banco duas vezes, e o índice
// único é o que torna isso inofensivo. O resultado de cada mensagem é
// devolvido para que quem chamou distinga uma inserção de uma duplicata.
func (store *Store) InsertMessages(requestContext context.Context, messages []models.Message) ([]models.Message, error) {
	if len(messages) == 0 {
		return nil, nil
	}

	const insertMessage = `
		INSERT INTO messages
			(conversation_id, sequence, sender_id, client_id, body, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (sender_id, client_id) DO NOTHING`

	const bumpSequence = `
		UPDATE conversations
		SET last_sequence = ?
		WHERE id = ? AND last_sequence < ?`

	var stored []models.Message

	failure := store.withTransaction(requestContext, func(transaction *sql.Tx) error {
		for _, message := range messages {
			result, failure := transaction.ExecContext(requestContext, insertMessage,
				message.ConversationID, message.Sequence, message.SenderID,
				message.ClientID, message.Body, message.CreatedAt)
			if failure != nil {
				return fmt.Errorf("insert message: %w", failure)
			}

			affected, failure := result.RowsAffected()
			if failure != nil {
				return fmt.Errorf("insert message: read affected rows: %w", failure)
			}

			// Uma duplicata (mesmo remetente e client_id) não afeta
			// nenhuma linha e simplesmente não é devolvida, o que torna o
			// reenvio inofensivo.
			if affected == 0 {
				continue
			}

			messageID, failure := result.LastInsertId()
			if failure != nil {
				return fmt.Errorf("insert message: read id: %w", failure)
			}
			message.ID = messageID
			stored = append(stored, message)

			// A condição `last_sequence < ?` mantém o contador monotônico
			// mesmo com vários workers confirmando lotes fora de ordem.
			if _, failure := transaction.ExecContext(requestContext, bumpSequence,
				message.Sequence, message.ConversationID, message.Sequence); failure != nil {
				return fmt.Errorf("update last_sequence: %w", failure)
			}
		}
		return nil
	})
	if failure != nil {
		return nil, failure
	}

	return stored, nil
}

// LastSequence devolve a maior sequence atribuída numa conversa, ou 0
// quando ainda não há mensagens. O hub a usa para inicializar seu
// contador em memória ao reiniciar.
func (store *Store) LastSequence(requestContext context.Context, conversationID int64) (int64, error) {
	const query = `SELECT last_sequence FROM conversations WHERE id = ?`

	var sequence int64
	failure := store.database.QueryRowContext(requestContext, query, conversationID).Scan(&sequence)
	if errors.Is(failure, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if failure != nil {
		return 0, fmt.Errorf("read last sequence: %w", failure)
	}

	return sequence, nil
}

// ListMessages devolve até limit mensagens de uma conversa, das mais
// novas para as mais antigas, opcionalmente anteriores a beforeSequence.
//
// A consulta anda para trás (sequence < before, DESC) para que a página
// seja a janela mais recente, e depois é invertida em Go para entregar a
// ordem crescente, que é o que a tela de chat desenha.
func (store *Store) ListMessages(requestContext context.Context, conversationID, beforeSequence int64, limit int) ([]models.Message, error) {
	query := `
		SELECT ` + messageColumns + `
		FROM messages
		WHERE conversation_id = ?
		  AND (? = 0 OR sequence < ?)
		ORDER BY sequence DESC
		LIMIT ?`

	rows, failure := store.database.QueryContext(requestContext, query, conversationID, beforeSequence, beforeSequence, limit)
	if failure != nil {
		return nil, fmt.Errorf("list messages: %w", failure)
	}
	defer rows.Close()

	messages, failure := scanMessages(rows)
	if failure != nil {
		return nil, failure
	}

	reverseMessages(messages)
	return messages, nil
}

// ListMessagesAfter devolve todas as mensagens com sequence maior que a
// informada, em ordem crescente. É o preenchimento usado quando um
// cliente reconecta e pede o que perdeu.
func (store *Store) ListMessagesAfter(requestContext context.Context, conversationID, afterSequence int64, limit int) ([]models.Message, error) {
	query := `
		SELECT ` + messageColumns + `
		FROM messages
		WHERE conversation_id = ? AND sequence > ?
		ORDER BY sequence
		LIMIT ?`

	rows, failure := store.database.QueryContext(requestContext, query, conversationID, afterSequence, limit)
	if failure != nil {
		return nil, fmt.Errorf("list messages after: %w", failure)
	}
	defer rows.Close()

	return scanMessages(rows)
}

// MarkDelivered avança a marca de entrega do membro.
//
// MAX(atual, novo) torna a atualização monotônica: uma confirmação fora
// de ordem nunca pode mover a marca para trás, o que faria reaparecer um
// indicador já entregue.
func (store *Store) MarkDelivered(requestContext context.Context, conversationID, userID, upToSequence int64) error {
	const query = `
		UPDATE conversation_members
		SET last_delivered = MAX(last_delivered, ?)
		WHERE conversation_id = ? AND user_id = ?`

	result, failure := store.database.ExecContext(requestContext, query, upToSequence, conversationID, userID)
	if failure != nil {
		return fmt.Errorf("mark delivered: %w", failure)
	}

	return requireAffected(result, "mark delivered")
}

// MarkRead avança a marca de leitura do membro, e junto a de entrega, já
// que ler implica ter recebido.
func (store *Store) MarkRead(requestContext context.Context, conversationID, userID, upToSequence int64) error {
	const query = `
		UPDATE conversation_members
		SET last_read = MAX(last_read, ?),
		    last_delivered = MAX(last_delivered, ?)
		WHERE conversation_id = ? AND user_id = ?`

	result, failure := store.database.ExecContext(requestContext, query, upToSequence, upToSequence, conversationID, userID)
	if failure != nil {
		return fmt.Errorf("mark read: %w", failure)
	}

	return requireAffected(result, "mark read")
}

// Receipt é o estado combinado de confirmação de um membro numa conversa,
// acumulado pelo hub entre duas gravações. Uma marca zero significa "sem
// mudança" para aquela coluna.
type Receipt struct {
	ConversationID int64
	UserID         int64
	Delivered      int64
	Read           int64
}

// ApplyReceipts grava muitas confirmações numa transação.
//
// O hub junta toda confirmação de entrega/leitura que chega numa janela
// curta num único Receipt por membro, então uma rajada de confirmações
// custa uma transação em vez de uma gravação cada. A atualização usa o
// mesmo MAX monotônico de MarkDelivered/MarkRead, e ler continua
// implicando entrega. Um membro que saiu da conversa nesse meio-tempo
// simplesmente não casa com nenhuma linha, o que não é erro aqui.
func (store *Store) ApplyReceipts(requestContext context.Context, receipts []Receipt) error {
	if len(receipts) == 0 {
		return nil
	}

	const query = `
		UPDATE conversation_members
		SET last_delivered = MAX(last_delivered, ?, ?),
		    last_read = MAX(last_read, ?)
		WHERE conversation_id = ? AND user_id = ?`

	return store.withTransaction(requestContext, func(transaction *sql.Tx) error {
		for _, receipt := range receipts {
			if _, failure := transaction.ExecContext(requestContext, query,
				receipt.Delivered, receipt.Read, receipt.Read, receipt.ConversationID, receipt.UserID); failure != nil {
				return fmt.Errorf("apply receipt (conversation %d, user %d): %w",
					receipt.ConversationID, receipt.UserID, failure)
			}
		}
		return nil
	})
}

// requireAffected converte uma atualização sem linhas afetadas em
// ErrNotFound, para que um status vindo de quem não é membro seja
// informado em vez de ignorado em silêncio.
func requireAffected(result sql.Result, action string) error {
	affected, failure := result.RowsAffected()
	if failure != nil {
		return fmt.Errorf("%s: read affected rows: %w", action, failure)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// scanMessages consome um resultado de consulta para um slice.
func scanMessages(rows *sql.Rows) ([]models.Message, error) {
	messages := make([]models.Message, 0)
	for rows.Next() {
		var message models.Message
		failure := rows.Scan(&message.ID, &message.ConversationID, &message.Sequence,
			&message.SenderID, &message.ClientID, &message.Body, &message.CreatedAt)
		if failure != nil {
			return nil, fmt.Errorf("scan message: %w", failure)
		}
		messages = append(messages, message)
	}
	if failure := rows.Err(); failure != nil {
		return nil, fmt.Errorf("scan messages: %w", failure)
	}

	return messages, nil
}

// reverseMessages inverte o slice no lugar, transformando o resultado DESC
// de ListMessages na ordem crescente que a API promete.
func reverseMessages(messages []models.Message) {
	for left, right := 0, len(messages)-1; left < right; left, right = left+1, right-1 {
		messages[left], messages[right] = messages[right], messages[left]
	}
}
