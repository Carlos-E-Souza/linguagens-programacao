package httputil

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/db"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/hub"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/models"
)

// userResult é um usuário como devolvido pela busca, com o indicador de
// presença de que o cliente precisa para mostrar quem está online.
type userResult struct {
	models.User
	Online bool `json:"online"`
}

// handleSearchUsers responde GET /api/users?search=<termo>.
func (server *Server) handleSearchUsers(writer http.ResponseWriter, request *http.Request) {
	userID, found := server.currentUser(writer, request)
	if !found {
		return
	}

	term := request.URL.Query().Get("search")

	users, failure := server.store.SearchUsers(request.Context(), term, userID, maxSearchResults)
	if failure != nil {
		logRequestError(request, "search_users", failure)
		WriteError(writer, http.StatusInternalServerError, "internal_error", "could not search users")
		return
	}

	results := make([]userResult, 0, len(users))
	for _, user := range users {
		results = append(results, userResult{User: user, Online: server.isOnline(user.ID)})
	}

	WriteJSON(writer, http.StatusOK, results)
}

// handleListConversations responde GET /api/conversations.
//
// Os membros são buscados por conversa para que o cliente mostre os
// grupos sem uma segunda ida ao servidor. São N+1 consultas, o que é
// aceitável aqui porque um usuário participa de um número limitado de
// conversas; se isso mudar, este é o primeiro lugar a agrupar em lote.
func (server *Server) handleListConversations(writer http.ResponseWriter, request *http.Request) {
	userID, found := server.currentUser(writer, request)
	if !found {
		return
	}

	conversations, failure := server.store.ListUserConversations(request.Context(), userID)
	if failure != nil {
		logRequestError(request, "list_conversations", failure)
		WriteError(writer, http.StatusInternalServerError, "internal_error", "could not list conversations")
		return
	}

	for index := range conversations {
		members, failure := server.store.ListMembers(request.Context(), conversations[index].ID)
		if failure != nil {
			logRequestError(request, "list_members", failure)
			WriteError(writer, http.StatusInternalServerError, "internal_error", "could not list members")
			return
		}
		for memberIndex := range members {
			members[memberIndex].Online = server.isOnline(members[memberIndex].UserID)
		}
		conversations[index].Members = members
	}

	WriteJSON(writer, http.StatusOK, conversations)
}

// createConversationRequest é o corpo de POST /api/conversations.
type createConversationRequest struct {
	Type    string  `json:"type"`
	Name    string  `json:"name"`
	Members []int64 `json:"members"`
}

// handleCreateConversation responde POST /api/conversations.
//
// Uma conversa individual é idempotente: pedir duas vezes devolve a
// existente com 200 em vez de criar uma duplicata, o que torna um clique
// duplo inofensivo.
func (server *Server) handleCreateConversation(writer http.ResponseWriter, request *http.Request) {
	userID, found := server.currentUser(writer, request)
	if !found {
		return
	}

	var requestBody createConversationRequest
	if failure := ReadJSON(writer, request, &requestBody); failure != nil {
		WriteError(writer, http.StatusBadRequest, "invalid_body", failure.Error())
		return
	}

	switch requestBody.Type {
	case models.ConversationDirect:
		server.createDirectConversation(writer, request, userID, requestBody)
	case models.ConversationGroup:
		server.createGroupConversation(writer, request, userID, requestBody)
	default:
		WriteError(writer, http.StatusBadRequest, "invalid_type",
			`type must be "direct" or "group"`)
	}
}

// createDirectConversation trata o pedido de uma conversa 1:1.
func (server *Server) createDirectConversation(writer http.ResponseWriter, request *http.Request, userID int64, requestBody createConversationRequest) {
	if len(requestBody.Members) != 1 {
		WriteError(writer, http.StatusBadRequest, "invalid_members",
			"a direct conversation requires exactly one other member")
		return
	}

	otherID := requestBody.Members[0]
	if otherID == userID {
		WriteError(writer, http.StatusBadRequest, "invalid_members",
			"cannot start a direct conversation with yourself")
		return
	}

	// Reaproveita a conversa existente quando houver uma.
	existing, failure := server.store.GetDirectConversation(request.Context(), userID, otherID)
	if failure == nil {
		server.respondWithConversation(writer, request, existing, http.StatusOK)
		return
	}
	if !errors.Is(failure, db.ErrNotFound) {
		logRequestError(request, "get_direct_conversation", failure)
		WriteError(writer, http.StatusInternalServerError, "internal_error", "could not look up the conversation")
		return
	}

	conversation, failure := server.store.CreateConversation(request.Context(),
		models.ConversationDirect, "", userID, []int64{userID, otherID}, nil)
	if failure != nil {
		if errors.Is(failure, db.ErrNotFound) {
			WriteError(writer, http.StatusBadRequest, "unknown_member", "that user does not exist")
			return
		}
		logRequestError(request, "create_conversation", failure)
		WriteError(writer, http.StatusInternalServerError, "internal_error", "could not create the conversation")
		return
	}

	slog.Info("direct conversation created", "conversation_id", conversation.ID, "created_by", userID)

	server.notifyConversation(request, conversation.ID)

	server.respondWithConversation(writer, request, conversation, http.StatusCreated)
}

// createGroupConversation trata o pedido de criação de um grupo.
func (server *Server) createGroupConversation(writer http.ResponseWriter, request *http.Request, userID int64, requestBody createConversationRequest) {
	name := requestBody.Name
	if name == "" {
		WriteError(writer, http.StatusBadRequest, "invalid_name", "a group requires a name")
		return
	}

	// Quem cria é sempre membro e sempre admin, independentemente do que
	// diz o corpo da requisição.
	memberIDs := []int64{userID}
	seen := map[int64]bool{userID: true}
	for _, memberID := range requestBody.Members {
		if seen[memberID] {
			continue
		}
		seen[memberID] = true
		memberIDs = append(memberIDs, memberID)
	}

	roles := map[int64]string{userID: models.RoleAdmin}

	conversation, failure := server.store.CreateConversation(request.Context(),
		models.ConversationGroup, name, userID, memberIDs, roles)
	if failure != nil {
		if errors.Is(failure, db.ErrNotFound) {
			WriteError(writer, http.StatusBadRequest, "unknown_member", "one of those users does not exist")
			return
		}
		logRequestError(request, "create_group", failure)
		WriteError(writer, http.StatusInternalServerError, "internal_error", "could not create the group")
		return
	}

	slog.Info("group created", "conversation_id", conversation.ID, "created_by", userID, "members", len(memberIDs))

	server.notifyConversation(request, conversation.ID)

	server.respondWithConversation(writer, request, conversation, http.StatusCreated)
}

// respondWithConversation carrega os membros e escreve a conversa.
func (server *Server) respondWithConversation(writer http.ResponseWriter, request *http.Request, conversation models.Conversation, status int) {
	members, failure := server.store.ListMembers(request.Context(), conversation.ID)
	if failure != nil {
		logRequestError(request, "list_members", failure)
		WriteError(writer, http.StatusInternalServerError, "internal_error", "could not list members")
		return
	}
	for index := range members {
		members[index].Online = server.isOnline(members[index].UserID)
	}
	conversation.Members = members

	WriteJSON(writer, status, conversation)
}

// addMembersRequest é o corpo de POST /api/conversations/{id}/members.
type addMembersRequest struct {
	Members []int64 `json:"members"`
}

// handleAddMembers responde POST /api/conversations/{id}/members.
func (server *Server) handleAddMembers(writer http.ResponseWriter, request *http.Request) {
	userID, found := server.currentUser(writer, request)
	if !found {
		return
	}

	conversation, found := server.requireMembership(writer, request, userID)
	if !found {
		return
	}

	if conversation.Type != models.ConversationGroup {
		WriteError(writer, http.StatusBadRequest, "not_a_group", "members can only be added to a group")
		return
	}

	var requestBody addMembersRequest
	if failure := ReadJSON(writer, request, &requestBody); failure != nil {
		WriteError(writer, http.StatusBadRequest, "invalid_body", failure.Error())
		return
	}
	if len(requestBody.Members) == 0 {
		WriteError(writer, http.StatusBadRequest, "invalid_members", "at least one member is required")
		return
	}

	if failure := server.store.AddMembers(request.Context(), conversation.ID, requestBody.Members); failure != nil {
		if errors.Is(failure, db.ErrNotFound) {
			WriteError(writer, http.StatusBadRequest, "unknown_member", "one of those users does not exist")
			return
		}
		logRequestError(request, "add_members", failure)
		WriteError(writer, http.StatusInternalServerError, "internal_error", "could not add members")
		return
	}

	server.notifyConversation(request, conversation.ID)

	server.respondWithConversation(writer, request, conversation, http.StatusOK)
}

// handleRemoveMember responde DELETE /api/conversations/{id}/members/{userId}.
//
// Um usuário sempre pode remover a si mesmo; remover outra pessoa exige o
// papel de admin. Só grupos têm membros removíveis: sair de uma conversa
// individual a deixaria órfã, e o próximo POST /api/conversations para o
// mesmo par criaria uma segunda.
func (server *Server) handleRemoveMember(writer http.ResponseWriter, request *http.Request) {
	userID, found := server.currentUser(writer, request)
	if !found {
		return
	}

	targetID, failure := strconv.ParseInt(request.PathValue("userId"), 10, 64)
	if failure != nil || targetID <= 0 {
		WriteError(writer, http.StatusBadRequest, "invalid_user_id", "userId must be a positive integer")
		return
	}

	conversation, found := server.requireMembership(writer, request, userID)
	if !found {
		return
	}

	if conversation.Type != models.ConversationGroup {
		WriteError(writer, http.StatusBadRequest, "not_a_group", "members can only be removed from a group")
		return
	}

	if targetID != userID {
		role, failure := server.store.GetMemberRole(request.Context(), conversation.ID, userID)
		if failure != nil {
			logRequestError(request, "get_member_role", failure)
			WriteError(writer, http.StatusInternalServerError, "internal_error", "could not verify permissions")
			return
		}
		if role != models.RoleAdmin {
			WriteError(writer, http.StatusForbidden, "not_admin", "only an admin can remove other members")
			return
		}
	}

	if failure := server.store.RemoveMember(request.Context(), conversation.ID, targetID); failure != nil {
		if errors.Is(failure, db.ErrNotFound) {
			WriteError(writer, http.StatusNotFound, "not_a_member", "that user is not a member of this conversation")
			return
		}
		logRequestError(request, "remove_member", failure)
		WriteError(writer, http.StatusInternalServerError, "internal_error", "could not remove the member")
		return
	}

	slog.Info("member removed", "conversation_id", conversation.ID, "user_id", targetID, "by", userID)

	// O usuário removido não é mais membro, então é indicado explicitamente:
	// sem isso ele nunca saberia que a conversa sumiu para ele.
	server.notifyConversation(request, conversation.ID, targetID)

	WriteJSON(writer, http.StatusOK, map[string]any{"conversation_id": conversation.ID, "user_id": targetID})
}

// handleListMessages responde GET /api/conversations/{id}/messages.
//
// A resposta vem sempre em ordem crescente de sequence, que é a ordem em
// que a tela de chat desenha, independentemente da leitura DESC feita
// pela consulta.
func (server *Server) handleListMessages(writer http.ResponseWriter, request *http.Request) {
	userID, found := server.currentUser(writer, request)
	if !found {
		return
	}

	conversation, found := server.requireMembership(writer, request, userID)
	if !found {
		return
	}

	before, failure := queryInt64(request, "before", 0)
	if failure != nil {
		WriteError(writer, http.StatusBadRequest, "invalid_before", "before must be a non-negative integer")
		return
	}

	limit, failure := queryInt(request, "limit", defaultMessagePage)
	if failure != nil {
		WriteError(writer, http.StatusBadRequest, "invalid_limit", "limit must be a positive integer")
		return
	}
	if limit > maxMessagePage {
		limit = maxMessagePage
	}
	if limit < 1 {
		limit = defaultMessagePage
	}

	messages, failure := server.store.ListMessages(request.Context(), conversation.ID, before, limit)
	if failure != nil {
		logRequestError(request, "list_messages", failure)
		WriteError(writer, http.StatusInternalServerError, "internal_error", "could not load messages")
		return
	}

	WriteJSON(writer, http.StatusOK, messages)
}

// requireMembership resolve o valor {id} do caminho e confere que quem
// chama participa daquela conversa.
//
// As duas falhas escrevem a própria resposta, então quem chama só precisa
// checar o booleano. Responder 404 em vez de 403 para quem não é membro
// evita revelar que a conversa existe.
func (server *Server) requireMembership(writer http.ResponseWriter, request *http.Request, userID int64) (models.Conversation, bool) {
	conversationID, failure := strconv.ParseInt(request.PathValue("id"), 10, 64)
	if failure != nil || conversationID <= 0 {
		WriteError(writer, http.StatusBadRequest, "invalid_id", "id must be a positive integer")
		return models.Conversation{}, false
	}

	conversation, failure := server.store.GetConversation(request.Context(), conversationID)
	if failure != nil {
		if errors.Is(failure, db.ErrNotFound) {
			WriteError(writer, http.StatusNotFound, "not_found", "conversation not found")
			return models.Conversation{}, false
		}
		logRequestError(request, "get_conversation", failure)
		WriteError(writer, http.StatusInternalServerError, "internal_error", "could not load the conversation")
		return models.Conversation{}, false
	}

	isMember, failure := server.store.IsMember(request.Context(), conversationID, userID)
	if failure != nil {
		logRequestError(request, "is_member", failure)
		WriteError(writer, http.StatusInternalServerError, "internal_error", "could not verify membership")
		return models.Conversation{}, false
	}
	if !isMember {
		WriteError(writer, http.StatusNotFound, "not_found", "conversation not found")
		return models.Conversation{}, false
	}

	return conversation, true
}

// queryInt lê um parâmetro de query inteiro opcional.
func queryInt(request *http.Request, name string, fallback int) (int, error) {
	rawText := request.URL.Query().Get(name)
	if rawText == "" {
		return fallback, nil
	}
	value, failure := strconv.Atoi(rawText)
	if failure != nil || value < 0 {
		return 0, errors.New("invalid integer query parameter")
	}
	return value, nil
}

// queryInt64 lê um parâmetro de query inteiro de 64 bits opcional.
func queryInt64(request *http.Request, name string, fallback int64) (int64, error) {
	rawText := request.URL.Query().Get(name)
	if rawText == "" {
		return fallback, nil
	}
	value, failure := strconv.ParseInt(rawText, 10, 64)
	if failure != nil || value < 0 {
		return 0, errors.New("invalid integer query parameter")
	}
	return value, nil
}

// notifyConversation avisa o hub que a participação numa conversa mudou,
// para que os membros conectados atualizem a lista de membros.
//
// É melhor esforço de propósito: a chamada REST já deu certo e seu
// resultado é válido haja ou não algum cliente conectado, então a falta
// do hub não pode transformar a requisição em erro.
//
// formerMembers são usuários que também precisam receber a atualização
// embora não sejam mais membros, como quem acabou de ser removido.
func (server *Server) notifyConversation(request *http.Request, conversationID int64, formerMembers ...int64) {
	if server.hub == nil {
		return
	}

	server.hub.Notify(request.Context(), hub.Notification{
		Type:           hub.NotifyConversationUpdated,
		ConversationID: conversationID,
		UserIDs:        formerMembers,
	})
}
