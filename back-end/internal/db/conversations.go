package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/models"
)

// CreateConversation insere uma conversa junto com seus membros numa única
// transação.
//
// A transação não é opcional: uma conversa sem membros seria
// inalcançável, e uma criada pela metade ficaria invisível justamente
// para os usuários que acabaram de criá-la.
func (store *Store) CreateConversation(
	requestContext context.Context,
	conversationType, name string,
	createdBy int64,
	memberIDs []int64,
	roles map[int64]string,
) (models.Conversation, error) {
	if conversationType != models.ConversationDirect && conversationType != models.ConversationGroup {
		return models.Conversation{}, fmt.Errorf("create conversation: invalid type %q", conversationType)
	}

	now := time.Now().UTC()
	var conversation models.Conversation

	failure := store.withTransaction(requestContext, func(transaction *sql.Tx) error {
		const insertConversation = `
			INSERT INTO conversations (type, name, created_by, last_sequence, created_at)
			VALUES (?, ?, ?, 0, ?)`

		// name é NULL numa conversa individual: a coluna permite, e uma
		// string vazia seria uma segunda forma de dizer "sem nome".
		var sqlName any
		if name != "" {
			sqlName = name
		}

		result, failure := transaction.ExecContext(requestContext, insertConversation, conversationType, sqlName, createdBy, now)
		if failure != nil {
			return fmt.Errorf("insert conversation: %w", failure)
		}

		conversationID, failure := result.LastInsertId()
		if failure != nil {
			return fmt.Errorf("insert conversation: read id: %w", failure)
		}

		const insertMember = `
			INSERT INTO conversation_members
				(conversation_id, user_id, role, last_delivered, last_read, joined_at)
			VALUES (?, ?, ?, 0, 0, ?)`

		for _, userID := range memberIDs {
			role := roles[userID]
			if role == "" {
				role = models.RoleMember
			}
			if _, failure := transaction.ExecContext(requestContext, insertMember, conversationID, userID, role, now); failure != nil {
				if isForeignKeyViolation(failure) {
					return fmt.Errorf("add member %d: %w", userID, ErrNotFound)
				}
				return fmt.Errorf("add member %d: %w", userID, failure)
			}
		}

		conversation = models.Conversation{
			ID:           conversationID,
			Type:         conversationType,
			Name:         name,
			CreatedBy:    createdBy,
			LastSequence: 0,
			CreatedAt:    now,
		}
		return nil
	})
	if failure != nil {
		return models.Conversation{}, failure
	}

	return conversation, nil
}

// GetConversation carrega uma conversa pelo ID.
func (store *Store) GetConversation(requestContext context.Context, conversationID int64) (models.Conversation, error) {
	const query = `
		SELECT id, type, name, created_by, last_sequence, created_at
		FROM conversations
		WHERE id = ?`

	return scanConversation(store.database.QueryRowContext(requestContext, query, conversationID))
}

// GetDirectConversation devolve a conversa 1:1 existente entre dois
// usuários, ou ErrNotFound quando eles nunca conversaram.
//
// A contagem de membros vem de uma subconsulta em conversation_members e
// não de COUNT(*) sobre as linhas do join: os dois joins acima já
// restringem o resultado a este par, então contar as linhas do join daria
// sempre 1 e a cláusula HAVING nunca casaria.
func (store *Store) GetDirectConversation(requestContext context.Context, userA, userB int64) (models.Conversation, error) {
	const query = `
		SELECT c.id, c.type, c.name, c.created_by, c.last_sequence, c.created_at
		FROM conversations c
		JOIN conversation_members ma ON ma.conversation_id = c.id AND ma.user_id = ?
		JOIN conversation_members mb ON mb.conversation_id = c.id AND mb.user_id = ?
		WHERE c.type = ?
		  AND (SELECT COUNT(*) FROM conversation_members m
		       WHERE m.conversation_id = c.id) = 2
		LIMIT 1`

	return scanConversation(store.database.QueryRowContext(requestContext, query, userA, userB, models.ConversationDirect))
}

// ListUserConversations devolve todas as conversas de que o usuário
// participa, com a contagem de não lidas e a última mensagem, da atividade
// mais recente para a mais antiga.
//
// As não lidas contam as mensagens dos outros membros depois do que este
// membro já leu. As mensagens do próprio membro nunca contam: enviar não
// move a marca de leitura, então last_sequence - last_read mostraria um
// contador para mensagens que o próprio usuário escreveu.
//
// "Atividade mais recente" é o horário da última mensagem, ou o horário de
// criação numa conversa sem mensagens. Ordenar por last_sequence
// classificaria as conversas pela quantidade de mensagens, não pelo último
// uso. Todo horário é gravado em UTC pelo mesmo driver, então compará-los
// como texto segue a ordem cronológica.
func (store *Store) ListUserConversations(requestContext context.Context, userID int64) ([]models.Conversation, error) {
	const query = `
		SELECT
			c.id, c.type, c.name, c.created_by, c.last_sequence, c.created_at,
			(SELECT COUNT(*) FROM messages um
			 WHERE um.conversation_id = c.id AND um.sequence > m.last_read
			   AND um.sender_id != m.user_id) AS unread_count,
			lm.id, lm.sequence, lm.sender_id, lm.client_id, lm.body, lm.created_at
		FROM conversations c
		JOIN conversation_members m ON m.conversation_id = c.id
		LEFT JOIN messages lm ON lm.conversation_id = c.id
			AND lm.sequence = (SELECT MAX(sequence) FROM messages WHERE conversation_id = c.id)
		WHERE m.user_id = ?
		ORDER BY COALESCE(lm.created_at, c.created_at) DESC, c.id DESC`

	rows, failure := store.database.QueryContext(requestContext, query, userID)
	if failure != nil {
		return nil, fmt.Errorf("list user conversations: %w", failure)
	}
	defer rows.Close()

	conversations := make([]models.Conversation, 0)
	for rows.Next() {
		var conversation models.Conversation
		var name sql.NullString

		// As colunas da última mensagem são NULL numa conversa vazia por
		// causa do LEFT JOIN, daí os destinos anuláveis.
		var (
			lastID, lastSequence, lastSender sql.NullInt64
			lastClientID, lastBody           sql.NullString
			lastCreatedAt                    sql.NullTime
		)

		failure := rows.Scan(&conversation.ID, &conversation.Type, &name, &conversation.CreatedBy,
			&conversation.LastSequence, &conversation.CreatedAt, &conversation.UnreadCount,
			&lastID, &lastSequence, &lastSender, &lastClientID, &lastBody, &lastCreatedAt)
		if failure != nil {
			return nil, fmt.Errorf("scan conversation: %w", failure)
		}
		conversation.Name = name.String

		if lastID.Valid {
			conversation.LastMessage = &models.Message{
				ID:             lastID.Int64,
				ConversationID: conversation.ID,
				Sequence:       lastSequence.Int64,
				SenderID:       lastSender.Int64,
				ClientID:       lastClientID.String,
				Body:           lastBody.String,
				CreatedAt:      lastCreatedAt.Time,
			}
		}

		conversations = append(conversations, conversation)
	}
	if failure := rows.Err(); failure != nil {
		return nil, fmt.Errorf("list user conversations: %w", failure)
	}

	return conversations, nil
}

// scanConversation lê uma linha de conversa, tolerando o name NULL de uma
// conversa individual e convertendo sql.ErrNoRows em ErrNotFound.
func scanConversation(scanner rowScanner) (models.Conversation, error) {
	var conversation models.Conversation
	var name sql.NullString

	failure := scanner.Scan(&conversation.ID, &conversation.Type, &name, &conversation.CreatedBy,
		&conversation.LastSequence, &conversation.CreatedAt)
	if errors.Is(failure, sql.ErrNoRows) {
		return models.Conversation{}, ErrNotFound
	}
	if failure != nil {
		return models.Conversation{}, fmt.Errorf("scan conversation: %w", failure)
	}

	conversation.Name = name.String
	return conversation, nil
}

// ListMembers devolve os membros de uma conversa com os campos de exibição
// de que o cliente precisa, ordenados por username para a lista ser
// estável.
func (store *Store) ListMembers(requestContext context.Context, conversationID int64) ([]models.Member, error) {
	const query = `
		SELECT
			m.conversation_id, m.user_id, m.role,
			m.last_delivered, m.last_read, m.joined_at,
			u.username, u.display_name
		FROM conversation_members m
		JOIN users u ON u.id = m.user_id
		WHERE m.conversation_id = ?
		ORDER BY u.username`

	rows, failure := store.database.QueryContext(requestContext, query, conversationID)
	if failure != nil {
		return nil, fmt.Errorf("list members: %w", failure)
	}
	defer rows.Close()

	members := make([]models.Member, 0)
	for rows.Next() {
		var member models.Member
		failure := rows.Scan(&member.ConversationID, &member.UserID, &member.Role,
			&member.LastDelivered, &member.LastRead, &member.JoinedAt,
			&member.Username, &member.DisplayName)
		if failure != nil {
			return nil, fmt.Errorf("scan member: %w", failure)
		}
		members = append(members, member)
	}
	if failure := rows.Err(); failure != nil {
		return nil, fmt.Errorf("list members: %w", failure)
	}

	return members, nil
}

// IsMember informa se o usuário participa da conversa. Toda checagem de
// mensagem e de participação passa por aqui, então a autorização tem uma
// única implementação.
func (store *Store) IsMember(requestContext context.Context, conversationID, userID int64) (bool, error) {
	const query = `
		SELECT EXISTS (
			SELECT 1 FROM conversation_members
			WHERE conversation_id = ? AND user_id = ?
		)`

	var exists bool
	if failure := store.database.QueryRowContext(requestContext, query, conversationID, userID).Scan(&exists); failure != nil {
		return false, fmt.Errorf("check membership: %w", failure)
	}

	return exists, nil
}

// GetMemberRole devolve o papel do usuário na conversa, ou ErrNotFound
// quando ele não é membro.
func (store *Store) GetMemberRole(requestContext context.Context, conversationID, userID int64) (string, error) {
	const query = `
		SELECT role FROM conversation_members
		WHERE conversation_id = ? AND user_id = ?`

	var role string
	failure := store.database.QueryRowContext(requestContext, query, conversationID, userID).Scan(&role)
	if errors.Is(failure, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if failure != nil {
		return "", fmt.Errorf("get member role: %w", failure)
	}

	return role, nil
}

// AddMembers adiciona usuários a uma conversa, ignorando os que já estão
// nela, para que uma requisição repetida não seja erro.
//
// ON CONFLICT DO NOTHING se apoia na chave primária (conversation_id,
// user_id) em vez de checar cada usuário antes, o que geraria corrida.
func (store *Store) AddMembers(requestContext context.Context, conversationID int64, userIDs []int64) error {
	if len(userIDs) == 0 {
		return nil
	}

	const query = `
		INSERT INTO conversation_members
			(conversation_id, user_id, role, last_delivered, last_read, joined_at)
		VALUES (?, ?, ?, 0, 0, ?)
		ON CONFLICT (conversation_id, user_id) DO NOTHING`

	now := time.Now().UTC()

	return store.withTransaction(requestContext, func(transaction *sql.Tx) error {
		for _, userID := range userIDs {
			if _, failure := transaction.ExecContext(requestContext, query,
				conversationID, userID, models.RoleMember, now); failure != nil {
				if isForeignKeyViolation(failure) {
					return fmt.Errorf("add member %d: %w", userID, ErrNotFound)
				}
				return fmt.Errorf("add member %d: %w", userID, failure)
			}
		}
		return nil
	})
}

// RemoveMember remove um usuário de uma conversa.
//
// Remover quem não é membro é informado como ErrNotFound, para que o
// handler responda 404 em vez de fingir que funcionou.
func (store *Store) RemoveMember(requestContext context.Context, conversationID, userID int64) error {
	const query = `
		DELETE FROM conversation_members
		WHERE conversation_id = ? AND user_id = ?`

	result, failure := store.database.ExecContext(requestContext, query, conversationID, userID)
	if failure != nil {
		return fmt.Errorf("remove member: %w", failure)
	}

	affected, failure := result.RowsAffected()
	if failure != nil {
		return fmt.Errorf("remove member: read affected rows: %w", failure)
	}
	if affected == 0 {
		return ErrNotFound
	}

	return nil
}

// ListContacts devolve todos os usuários que compartilham ao menos uma
// conversa com o usuário dado. É o público das atualizações de presença.
func (store *Store) ListContacts(requestContext context.Context, userID int64) ([]int64, error) {
	const query = `
		SELECT DISTINCT other.user_id
		FROM conversation_members mine
		JOIN conversation_members other ON other.conversation_id = mine.conversation_id
		WHERE mine.user_id = ? AND other.user_id != ?`

	rows, failure := store.database.QueryContext(requestContext, query, userID, userID)
	if failure != nil {
		return nil, fmt.Errorf("list contacts: %w", failure)
	}
	defer rows.Close()

	contacts := make([]int64, 0)
	for rows.Next() {
		var contactID int64
		if failure := rows.Scan(&contactID); failure != nil {
			return nil, fmt.Errorf("scan contact: %w", failure)
		}
		contacts = append(contacts, contactID)
	}
	if failure := rows.Err(); failure != nil {
		return nil, fmt.Errorf("list contacts: %w", failure)
	}

	return contacts, nil
}
