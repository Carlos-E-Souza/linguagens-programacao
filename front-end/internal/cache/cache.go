package cache

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"

	_ "modernc.org/sqlite"
)

// appDirName é a pasta do cliente dentro de os.UserConfigDir().
const appDirName = "chat-client"

// lastUserFile guarda o nome do último usuário logado, para RestoreSession saber qual banco abrir.
const lastUserFile = "last-user"

// schema cria as tabelas do cache local. IF NOT EXISTS mantém a abertura idempotente.
const schema = `
CREATE TABLE IF NOT EXISTS session (
  id           INTEGER PRIMARY KEY CHECK (id = 1),
  token        TEXT NOT NULL,
  user_id      INTEGER NOT NULL,
  username     TEXT NOT NULL,
  display_name TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS conversations (
  id            INTEGER PRIMARY KEY,
  type          TEXT NOT NULL,
  name          TEXT NOT NULL DEFAULT '',
  created_by    INTEGER NOT NULL DEFAULT 0,
  last_sequence INTEGER NOT NULL DEFAULT 0,
  unread_count  INTEGER NOT NULL DEFAULT 0,
  created_at    TEXT NOT NULL,
  last_activity TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS members (
  conversation_id INTEGER NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
  user_id         INTEGER NOT NULL,
  username        TEXT NOT NULL,
  display_name    TEXT NOT NULL,
  role            TEXT NOT NULL,
  last_delivered  INTEGER NOT NULL DEFAULT 0,
  last_read       INTEGER NOT NULL DEFAULT 0,
  online          INTEGER NOT NULL DEFAULT 0,
  joined_at       TEXT NOT NULL,
  PRIMARY KEY (conversation_id, user_id)
);

CREATE TABLE IF NOT EXISTS messages (
  local_id        INTEGER PRIMARY KEY,
  id              INTEGER,
  conversation_id INTEGER NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
  sequence        INTEGER,
  sender_id       INTEGER NOT NULL,
  client_id       TEXT NOT NULL,
  body            TEXT NOT NULL,
  created_at      TEXT NOT NULL,
  status          TEXT NOT NULL,
  UNIQUE (sender_id, client_id)
);
CREATE INDEX IF NOT EXISTS idx_messages_conversation_sequence ON messages (conversation_id, sequence);

CREATE TABLE IF NOT EXISTS send_queue (
  client_id       TEXT PRIMARY KEY,
  conversation_id INTEGER NOT NULL,
  body            TEXT NOT NULL,
  enqueued_at     TEXT NOT NULL
);

-- Sequência até a qual a reconexão já recuperou todo o histórico novo.
CREATE TABLE IF NOT EXISTS sync_cursors (
  conversation_id INTEGER PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE,
  last_sequence   INTEGER NOT NULL DEFAULT 0
);

-- Texto ainda não enviado, mantido apenas no dispositivo deste usuário.
CREATE TABLE IF NOT EXISTS drafts (
  conversation_id INTEGER PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE,
  body            TEXT NOT NULL
);
`

// statusRank ordena os status para que uma atualização nunca faça uma mensagem "voltar" (ex.: read → sent).
// failed fica fora da escala: só é gravado explicitamente por UpdateStatus.
const statusRank = `CASE %s WHEN 'pending' THEN 0 WHEN 'sent' THEN 1 WHEN 'delivered' THEN 2 WHEN 'read' THEN 3 ELSE -1 END`

// Cache é o banco SQLite local de um usuário.
type Cache struct {
	database    *sql.DB
	changeMutex sync.Mutex
	revision    uint64
}

// Directory devolve a pasta de dados do cliente, criando-a se preciso.
func Directory() (string, error) {
	base, failure := os.UserConfigDir()
	if failure != nil {
		return "", fmt.Errorf("cache: pasta de configuração: %w", failure)
	}
	directory := filepath.Join(base, appDirName)
	if failure := os.MkdirAll(directory, 0o700); failure != nil {
		return "", fmt.Errorf("cache: criar %s: %w", directory, failure)
	}
	return directory, nil
}

var unsafeChars = regexp.MustCompile(`[^a-z0-9_-]`)

// PathFor devolve o caminho do banco do usuário dentro de dir.
func PathFor(directory, username string) string {
	name := unsafeChars.ReplaceAllString(strings.ToLower(username), "_")
	return filepath.Join(directory, name+".db")
}

// SaveLastUser registra o último usuário logado.
func SaveLastUser(directory, username string) error {
	return os.WriteFile(filepath.Join(directory, lastUserFile), []byte(username), 0o600)
}

// LoadLastUser devolve o último usuário logado, ou "" se não houver.
func LoadLastUser(directory string) (string, error) {
	data, failure := os.ReadFile(filepath.Join(directory, lastUserFile))
	if errors.Is(failure, os.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(data)), failure
}

// ClearLastUser apaga o registro do último usuário.
func ClearLastUser(directory string) error {
	failure := os.Remove(filepath.Join(directory, lastUserFile))
	if errors.Is(failure, os.ErrNotExist) {
		return nil
	}
	return failure
}

// Open abre (ou cria) o banco em path e aplica o esquema.
func Open(path string) (*Cache, error) {
	dataSourceName := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)"
	database, failure := sql.Open("sqlite", dataSourceName)
	if failure != nil {
		return nil, fmt.Errorf("cache: abrir %s: %w", path, failure)
	}
	// Uma conexão basta para o cliente e evita SQLITE_BUSY entre goroutines.
	database.SetMaxOpenConns(1)
	if _, failure := database.Exec(schema); failure != nil {
		database.Close()
		return nil, fmt.Errorf("cache: aplicar esquema: %w", failure)
	}
	// Ao atualizar um cache antigo, congela o ponto de partida antes de qualquer
	// atualização REST alterar a última mensagem da conversa.
	if _, failure := database.Exec(`INSERT INTO sync_cursors (conversation_id, last_sequence)
		SELECT c.id, COALESCE((SELECT MAX(m.sequence) FROM messages m WHERE m.conversation_id = c.id), 0)
		FROM conversations c WHERE NOT EXISTS (
			SELECT 1 FROM sync_cursors s WHERE s.conversation_id = c.id)`); failure != nil {
		database.Close()
		return nil, fmt.Errorf("cache: iniciar cursores de sincronização: %w", failure)
	}
	return &Cache{database: database}, nil
}

// Close fecha o banco.
func (localCache *Cache) Close() error {
	return localCache.database.Close()
}

// SaveSession guarda o token e o usuário logado.
func (localCache *Cache) SaveSession(requestContext context.Context, token string, user api.User) error {
	_, failure := localCache.database.ExecContext(requestContext, `
		INSERT INTO session (id, token, user_id, username, display_name) VALUES (1, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET token = excluded.token, user_id = excluded.user_id,
		  username = excluded.username, display_name = excluded.display_name`,
		token, user.ID, user.Username, user.DisplayName)
	return wrap("salvar sessão", failure)
}

// LoadSession devolve a sessão salva. found é false quando não há sessão.
func (localCache *Cache) LoadSession(requestContext context.Context) (token string, user api.User, found bool, failure error) {
	failure = localCache.database.QueryRowContext(requestContext, `SELECT token, user_id, username, display_name FROM session WHERE id = 1`).
		Scan(&token, &user.ID, &user.Username, &user.DisplayName)
	if errors.Is(failure, sql.ErrNoRows) {
		return "", api.User{}, false, nil
	}
	if failure != nil {
		return "", api.User{}, false, wrap("ler sessão", failure)
	}
	return token, user, true, nil
}

// ClearSession apaga o token salvo.
func (localCache *Cache) ClearSession(requestContext context.Context) error {
	_, failure := localCache.database.ExecContext(requestContext, `DELETE FROM session`)
	return wrap("apagar sessão", failure)
}

// SaveConversations grava (upsert) as conversas com seus membros e a última mensagem.
func (localCache *Cache) SaveConversations(requestContext context.Context, conversations []api.Conversation) error {
	return localCache.inTransaction(requestContext, func(transaction *sql.Tx) error {
		for _, conversation := range conversations {
			if failure := saveConversation(requestContext, transaction, conversation); failure != nil {
				return failure
			}
		}
		return nil
	})
}

// ReplaceConversations grava as conversas e apaga as que não estão na lista (o usuário saiu ou foi removido).
// Devolve os IDs apagados.
func (localCache *Cache) ReplaceConversations(requestContext context.Context, conversations []api.Conversation) ([]int64, error) {
	var removed []int64
	failure := localCache.inTransaction(requestContext, func(transaction *sql.Tx) error {
		var failure error
		removed, failure = replaceConversationsInTransaction(requestContext, transaction, conversations)
		return failure
	})
	return removed, failure
}

// Revision devolve a versão das alterações locais que afetam as conversas.
// Uma resposta REST iniciada nessa versão não pode substituir eventos mais novos.
func (localCache *Cache) Revision() uint64 {
	localCache.changeMutex.Lock()
	defer localCache.changeMutex.Unlock()
	return localCache.revision
}

// ReplaceConversationsIfCurrent só grava a resposta REST quando nenhum evento
// mudou o cache desde o início da requisição. A verificação e a gravação são
// protegidas pelo mesmo mutex para não haver uma alteração entre as duas.
func (localCache *Cache) ReplaceConversationsIfCurrent(requestContext context.Context, conversations []api.Conversation,
	revision uint64) (removed []int64, applied bool, failure error) {
	localCache.changeMutex.Lock()
	defer localCache.changeMutex.Unlock()
	if localCache.revision != revision {
		return nil, false, nil
	}
	failure = localCache.runTransaction(requestContext, func(transaction *sql.Tx) error {
		var transactionError error
		removed, transactionError = replaceConversationsInTransaction(requestContext, transaction, conversations)
		return transactionError
	})
	if failure != nil {
		return nil, false, failure
	}
	localCache.revision++
	return removed, true, nil
}

func replaceConversationsInTransaction(requestContext context.Context, transaction *sql.Tx, conversations []api.Conversation) ([]int64, error) {
	keep := make(map[int64]bool, len(conversations))
	for _, conversation := range conversations {
		keep[conversation.ID] = true
		if failure := saveConversation(requestContext, transaction, conversation); failure != nil {
			return nil, failure
		}
	}
	rows, failure := transaction.QueryContext(requestContext, `SELECT id FROM conversations`)
	if failure != nil {
		return nil, failure
	}
	var removed []int64
	for rows.Next() {
		var conversationID int64
		if failure := rows.Scan(&conversationID); failure != nil {
			rows.Close()
			return nil, failure
		}
		if !keep[conversationID] {
			removed = append(removed, conversationID)
		}
	}
	rows.Close()
	if failure := rows.Err(); failure != nil {
		return nil, failure
	}
	for _, conversationID := range removed {
		if _, failure := transaction.ExecContext(requestContext, `DELETE FROM conversations WHERE id = ?`, conversationID); failure != nil {
			return nil, failure
		}
	}
	return removed, nil
}

func saveConversation(requestContext context.Context, transaction *sql.Tx, conversation api.Conversation) error {
	activity := conversation.CreatedAt
	if conversation.LastMessage != nil && conversation.LastMessage.CreatedAt.After(activity) {
		activity = conversation.LastMessage.CreatedAt
	}
	_, failure := transaction.ExecContext(requestContext, `
		INSERT INTO conversations (id, type, name, created_by, last_sequence, unread_count, created_at, last_activity)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET type = excluded.type, name = excluded.name, created_by = excluded.created_by,
		  last_sequence = MAX(conversations.last_sequence, excluded.last_sequence),
		  unread_count = excluded.unread_count, created_at = excluded.created_at,
		  last_activity = MAX(conversations.last_activity, excluded.last_activity)`,
		conversation.ID, conversation.Type, conversation.Name, conversation.CreatedBy, conversation.LastSequence, conversation.UnreadCount,
		formatTime(conversation.CreatedAt), formatTime(activity))
	if failure != nil {
		return fmt.Errorf("salvar conversa %d: %w", conversation.ID, failure)
	}

	if _, failure := transaction.ExecContext(requestContext, `DELETE FROM members WHERE conversation_id = ?`, conversation.ID); failure != nil {
		return failure
	}
	for _, member := range conversation.Members {
		_, failure := transaction.ExecContext(requestContext, `
			INSERT INTO members (conversation_id, user_id, username, display_name, role, last_delivered, last_read,
			  online, joined_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			conversation.ID, member.UserID, member.Username, member.DisplayName, member.Role, member.LastDelivered, member.LastRead, member.Online,
			formatTime(member.JoinedAt))
		if failure != nil {
			return fmt.Errorf("salvar membro %d da conversa %d: %w", member.UserID, conversation.ID, failure)
		}
	}

	if conversation.LastMessage != nil {
		message := *conversation.LastMessage
		message.ConversationID = conversation.ID
		if failure := saveMessage(requestContext, transaction, message); failure != nil {
			return failure
		}
	}
	// As posições dos membros vieram do servidor: o status das mensagens próprias pode ter avançado.
	_, failure = refreshOwnStatuses(requestContext, transaction, conversation.ID)
	return failure
}

// conversationColumns são as colunas lidas por scanConversation.
const conversationColumns = `id, type, name, created_by, last_sequence, unread_count, created_at`

func scanConversation(scanner interface{ Scan(...any) error }) (api.Conversation, error) {
	var conversation api.Conversation
	var createdAt string
	failure := scanner.Scan(&conversation.ID, &conversation.Type, &conversation.Name, &conversation.CreatedBy, &conversation.LastSequence, &conversation.UnreadCount, &createdAt)
	conversation.CreatedAt = parseTime(createdAt)
	return conversation, failure
}

// ListConversations devolve as conversas do cache, da atividade mais recente para a mais antiga.
func (localCache *Cache) ListConversations(requestContext context.Context) ([]api.Conversation, error) {
	rows, failure := localCache.database.QueryContext(requestContext, `SELECT `+conversationColumns+`
		FROM conversations ORDER BY last_activity DESC, id DESC`)
	if failure != nil {
		return nil, wrap("listar conversas", failure)
	}
	var conversations []api.Conversation
	for rows.Next() {
		conversation, failure := scanConversation(rows)
		if failure != nil {
			rows.Close()
			return nil, wrap("ler conversa", failure)
		}
		conversations = append(conversations, conversation)
	}
	rows.Close()
	if failure := rows.Err(); failure != nil {
		return nil, wrap("listar conversas", failure)
	}

	// Membros e última mensagem são lidos depois de fechar rows: há uma única conexão.
	for index := range conversations {
		if failure := localCache.fillConversation(requestContext, &conversations[index]); failure != nil {
			return nil, failure
		}
	}
	return conversations, nil
}

// GetConversation devolve uma conversa do cache, com membros e última mensagem. found é false se ela não existir.
func (localCache *Cache) GetConversation(requestContext context.Context, conversationID int64) (conversation api.Conversation, found bool, failure error) {
	conversation, failure = scanConversation(localCache.database.QueryRowContext(requestContext, `SELECT `+conversationColumns+`
		FROM conversations WHERE id = ?`, conversationID))
	if errors.Is(failure, sql.ErrNoRows) {
		return api.Conversation{}, false, nil
	}
	if failure != nil {
		return api.Conversation{}, false, wrap("ler conversa", failure)
	}
	if failure := localCache.fillConversation(requestContext, &conversation); failure != nil {
		return api.Conversation{}, false, failure
	}
	return conversation, true, nil
}

// fillConversation completa a conversa com os membros e a última mensagem.
func (localCache *Cache) fillConversation(requestContext context.Context, conversation *api.Conversation) error {
	var failure error
	if conversation.Members, failure = localCache.listMembers(requestContext, conversation.ID); failure != nil {
		return failure
	}
	last, failure := localCache.ListMessages(requestContext, conversation.ID, 0, 1)
	if failure != nil {
		return failure
	}
	conversation.LastMessage = nil
	if len(last) == 1 {
		conversation.LastMessage = &last[0]
	}
	return nil
}

func (localCache *Cache) listMembers(requestContext context.Context, conversationID int64) ([]api.Member, error) {
	rows, failure := localCache.database.QueryContext(requestContext, `
		SELECT user_id, username, display_name, role, last_delivered, last_read, online, joined_at
		FROM members WHERE conversation_id = ? ORDER BY display_name`, conversationID)
	if failure != nil {
		return nil, wrap("listar membros", failure)
	}
	defer rows.Close()
	members := []api.Member{}
	for rows.Next() {
		var member api.Member
		var joinedAt string
		if failure := rows.Scan(&member.UserID, &member.Username, &member.DisplayName, &member.Role, &member.LastDelivered, &member.LastRead,
			&member.Online, &joinedAt); failure != nil {
			return nil, wrap("ler membro", failure)
		}
		member.JoinedAt = parseTime(joinedAt)
		members = append(members, member)
	}
	return members, wrap("listar membros", rows.Err())
}

// SaveMessages grava (upsert) mensagens. A chave é (sender_id, client_id), a mesma do servidor; assim o ACK ou o
// histórico do servidor completam a mensagem pendente criada localmente, sem duplicar.
func (localCache *Cache) SaveMessages(requestContext context.Context, messages []api.Message) error {
	return localCache.inTransaction(requestContext, func(transaction *sql.Tx) error {
		touched := make(map[int64]bool)
		for _, message := range messages {
			if failure := saveMessage(requestContext, transaction, message); failure != nil {
				return failure
			}
			touched[message.ConversationID] = true
		}
		// O histórico do servidor chega como sent; as posições dos membros dizem se já foi entregue ou lido.
		for conversationID := range touched {
			if _, failure := refreshOwnStatuses(requestContext, transaction, conversationID); failure != nil {
				return failure
			}
		}
		return nil
	})
}

func saveMessage(requestContext context.Context, transaction *sql.Tx, message api.Message) error {
	if message.ClientID == "" {
		message.ClientID = fmt.Sprintf("server-%d", message.ID)
	}
	if message.Status == "" {
		message.Status = api.StatusSent
	}
	var messageID, sequence any
	if message.ID > 0 {
		messageID = message.ID
	}
	if message.Sequence > 0 {
		sequence = message.Sequence
	}
	query := fmt.Sprintf(`
		INSERT INTO messages (id, conversation_id, sequence, sender_id, client_id, body, created_at, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (sender_id, client_id) DO UPDATE SET
		  id = COALESCE(excluded.id, messages.id),
		  sequence = COALESCE(excluded.sequence, messages.sequence),
		  created_at = CASE WHEN excluded.sequence IS NOT NULL THEN excluded.created_at ELSE messages.created_at END,
		  status = CASE WHEN %s > %s THEN excluded.status ELSE messages.status END`,
		fmt.Sprintf(statusRank, "excluded.status"), fmt.Sprintf(statusRank, "messages.status"))
	_, failure := transaction.ExecContext(requestContext, query, messageID, message.ConversationID, sequence, message.SenderID, message.ClientID, message.Body,
		formatTime(message.CreatedAt), message.Status)
	if failure != nil {
		return fmt.Errorf("salvar mensagem %s: %w", message.ClientID, failure)
	}
	if message.Sequence > 0 {
		_, failure = transaction.ExecContext(requestContext, `
			UPDATE conversations SET last_sequence = MAX(last_sequence, ?), last_activity = MAX(last_activity, ?)
			WHERE id = ?`, message.Sequence, formatTime(message.CreatedAt), message.ConversationID)
	}
	return failure
}

// ListMessages devolve até limit mensagens com sequência menor que before, em ordem crescente de sequência.
// before = 0 pede as mais recentes, incluindo as pendentes (ainda sem sequência), que ficam no fim.
func (localCache *Cache) ListMessages(requestContext context.Context, conversationID, before int64, limit int) ([]api.Message, error) {
	query := `SELECT id, conversation_id, sequence, sender_id, client_id, body, created_at, status
		FROM messages WHERE conversation_id = ?`
	args := []any{conversationID}
	if before > 0 {
		query += ` AND sequence < ?`
		args = append(args, before)
	}
	// Pendentes (sequence NULL) contam como as mais recentes.
	query += ` ORDER BY sequence IS NULL DESC, sequence DESC, local_id DESC LIMIT ?`
	args = append(args, limit)

	rows, failure := localCache.database.QueryContext(requestContext, query, args...)
	if failure != nil {
		return nil, wrap("listar mensagens", failure)
	}
	defer rows.Close()
	var messages []api.Message
	for rows.Next() {
		var message api.Message
		var messageID, sequence sql.NullInt64
		var createdAt string
		if failure := rows.Scan(&messageID, &message.ConversationID, &sequence, &message.SenderID, &message.ClientID, &message.Body,
			&createdAt, &message.Status); failure != nil {
			return nil, wrap("ler mensagem", failure)
		}
		message.ID, message.Sequence, message.CreatedAt = messageID.Int64, sequence.Int64, parseTime(createdAt)
		messages = append(messages, message)
	}
	if failure := rows.Err(); failure != nil {
		return nil, wrap("listar mensagens", failure)
	}
	// A consulta vem da mais nova para a mais antiga; a interface quer ordem crescente.
	for left, right := 0, len(messages)-1; left < right; left, right = left+1, right-1 {
		messages[left], messages[right] = messages[right], messages[left]
	}
	return messages, nil
}

// LastSequence devolve a maior sequência de mensagem guardada da conversa.
func (localCache *Cache) LastSequence(requestContext context.Context, conversationID int64) (int64, error) {
	var sequence sql.NullInt64
	failure := localCache.database.QueryRowContext(requestContext, `SELECT MAX(sequence) FROM messages WHERE conversation_id = ?`, conversationID).
		Scan(&sequence)
	return sequence.Int64, wrap("última sequência", failure)
}

// UpdateStatus muda o status de uma mensagem identificada pelo client_id.
func (localCache *Cache) UpdateStatus(requestContext context.Context, clientID, status string) error {
	_, failure := localCache.database.ExecContext(requestContext, `UPDATE messages SET status = ? WHERE client_id = ?`, status, clientID)
	return wrap("atualizar status", failure)
}

func (localCache *Cache) inTransaction(requestContext context.Context, operation func(*sql.Tx) error) error {
	localCache.changeMutex.Lock()
	defer localCache.changeMutex.Unlock()
	if failure := localCache.runTransaction(requestContext, operation); failure != nil {
		return failure
	}
	localCache.revision++
	return nil
}

func (localCache *Cache) runTransaction(requestContext context.Context, operation func(*sql.Tx) error) error {
	transaction, failure := localCache.database.BeginTx(requestContext, nil)
	if failure != nil {
		return wrap("iniciar transação", failure)
	}
	if failure := operation(transaction); failure != nil {
		transaction.Rollback()
		return wrap("transação", failure)
	}
	return wrap("confirmar transação", transaction.Commit())
}

func wrap(operation string, failure error) error {
	if failure == nil {
		return nil
	}
	return fmt.Errorf("cache: %s: %w", operation, failure)
}

// formatTime grava horários em UTC com precisão fixa, para que a comparação textual (MAX, ORDER BY) seja cronológica.
func formatTime(timestamp time.Time) string {
	return timestamp.UTC().Format("2006-01-02T15:04:05.000000000Z")
}

func parseTime(value string) time.Time {
	timestamp, failure := time.Parse(time.RFC3339Nano, value)
	if failure != nil {
		return time.Time{}
	}
	return timestamp
}
