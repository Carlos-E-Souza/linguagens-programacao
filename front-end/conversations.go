package main

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/events"
)

// maxGroupNameChars limita o nome do grupo na interface e aqui.
const maxGroupNameChars = 64

// SearchUsers busca usuários pelo nome ou nome de usuário, sem incluir o próprio usuário. Termo vazio devolve [].
func (app *App) SearchUsers(term string) ([]api.User, error) {
	userSession := app.current()
	if userSession == nil {
		return nil, errNoSession
	}
	term = strings.TrimSpace(term)
	if term == "" {
		return []api.User{}, nil
	}
	users, failure := app.apiClient.SearchUsers(userSession.sessionContext, term)
	if failure != nil {
		return nil, friendly(failure, nil)
	}
	return nonNil(users), nil
}

// CreateDirectConversation abre a conversa individual com o usuário, criando-a se ainda não existir.
func (app *App) CreateDirectConversation(userID int64) (api.Conversation, error) {
	userSession := app.current()
	if userSession == nil {
		return api.Conversation{}, errNoSession
	}
	if userID == userSession.user.ID {
		return api.Conversation{}, errors.New("Escolha outra pessoa para conversar.")
	}
	conversation, failure := app.apiClient.CreateConversation(userSession.sessionContext, api.ConversationDirect, "", []int64{userID})
	if failure != nil {
		return api.Conversation{}, friendly(failure, map[int]string{
			http.StatusBadRequest: "Esse usuário não existe mais.",
		})
	}
	return app.storeConversation(userSession, conversation)
}

// CreateGroup cria um grupo com o usuário como administrador.
func (app *App) CreateGroup(name string, memberIDs []int64) (api.Conversation, error) {
	userSession := app.current()
	if userSession == nil {
		return api.Conversation{}, errNoSession
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return api.Conversation{}, errors.New("Dê um nome ao grupo.")
	}
	if len([]rune(name)) > maxGroupNameChars {
		return api.Conversation{}, errors.New("O nome do grupo pode ter até 64 caracteres.")
	}
	if len(memberIDs) == 0 {
		return api.Conversation{}, errors.New("Escolha pelo menos uma pessoa para o grupo.")
	}
	conversation, failure := app.apiClient.CreateConversation(userSession.sessionContext, api.ConversationGroup, name, memberIDs)
	if failure != nil {
		return api.Conversation{}, friendly(failure, map[int]string{
			http.StatusBadRequest: "Não foi possível criar o grupo: confira o nome e as pessoas escolhidas.",
		})
	}
	return app.storeConversation(userSession, conversation)
}

// AddMembers adiciona pessoas a um grupo. A conversa atualizada chega pelo conversation.updated do servidor (ou,
// sem conexão, pela atualização da lista na próxima sincronização). Não há busca extra pelo REST aqui: a resposta
// dela pode sair antes de uma mudança seguinte e sobrescrever no cache um conversation.updated mais novo.
func (app *App) AddMembers(conversationID int64, memberIDs []int64) error {
	userSession := app.current()
	if userSession == nil {
		return errNoSession
	}
	if len(memberIDs) == 0 {
		return errors.New("Escolha pelo menos uma pessoa.")
	}
	if failure := app.apiClient.AddMembers(userSession.sessionContext, conversationID, memberIDs); failure != nil {
		return friendly(failure, map[int]string{
			http.StatusBadRequest: "Não foi possível adicionar: só grupos aceitam novos membros.",
			http.StatusForbidden:  "Você não participa mais deste grupo.",
			http.StatusNotFound:   "Este grupo não existe mais.",
		})
	}
	return nil
}

// RemoveMember remove um membro do grupo (só administradores) ou, com o próprio id, faz o usuário sair.
func (app *App) RemoveMember(conversationID, userID int64) error {
	userSession := app.current()
	if userSession == nil {
		return errNoSession
	}
	if failure := app.apiClient.RemoveMember(userSession.sessionContext, conversationID, userID); failure != nil {
		return friendly(failure, map[int]string{
			http.StatusBadRequest: "Só é possível remover membros de grupos.",
			http.StatusForbidden:  "Só administradores podem remover outros membros.",
			http.StatusNotFound:   "Essa pessoa não participa mais do grupo.",
		})
	}
	if userID == userSession.user.ID {
		app.forgetConversation(userSession, conversationID)
	}
	return nil
}

// storeConversation grava no cache a conversa devolvida pelo servidor e a devolve como o cache a vê (com não
// lidas e última mensagem, se já existia), avisando a interface.
func (app *App) storeConversation(userSession *session, conversation api.Conversation) (api.Conversation, error) {
	if _, failure := userSession.cache.ApplyConversationUpdate(userSession.sessionContext, conversation); failure != nil {
		log.Printf("salvar conversa criada: %v", failure)
		return conversation, nil
	}
	saved, found, failure := userSession.cache.GetConversation(userSession.sessionContext, conversation.ID)
	if failure != nil || !found {
		return conversation, nil
	}
	if app.isCurrent(userSession) {
		app.emit(events.ConversationUpdated, saved)
	}
	return saved, nil
}

// refreshConversation atualiza a lista pelo REST em segundo plano.
func (app *App) refreshConversation(userSession *session) {
	cached, failure := userSession.cache.ListConversations(userSession.sessionContext)
	if failure != nil {
		return
	}
	go app.refreshConversations(userSession, cached)
}

// forgetConversation apaga a conversa do cache e avisa a interface.
func (app *App) forgetConversation(userSession *session, conversationID int64) {
	if failure := userSession.cache.DeleteConversation(userSession.sessionContext, conversationID); failure != nil {
		log.Printf("%v", failure)
	}
	if app.isCurrent(userSession) {
		app.emit(events.ConversationRemoved, events.ConversationRemovedPayload{ConversationID: conversationID})
	}
}

// handleConversationUpdated trata o conversation.updated do servidor: grupo criado, membros adicionados ou
// removidos. Se o usuário não está mais entre os membros, foi removido: a conversa sai do cache e da interface.
func (app *App) handleConversationUpdated(userSession *session, data json.RawMessage) {
	var payload struct {
		Conversation api.Conversation `json:"conversation"`
	}
	if failure := json.Unmarshal(data, &payload); failure != nil || payload.Conversation.ID <= 0 {
		log.Printf("conversation.updated inválido: %s", data)
		return
	}
	conversation := payload.Conversation
	isMember := false
	for _, member := range conversation.Members {
		if member.UserID == userSession.user.ID {
			isMember = true
			break
		}
	}
	if !isMember {
		app.forgetConversation(userSession, conversation.ID)
		return
	}
	_, failure := userSession.cache.ApplyConversationUpdate(userSession.sessionContext, conversation)
	if failure != nil {
		log.Printf("%v", failure)
		return
	}
	app.emitConversation(userSession, conversation.ID)
	// O evento não inclui presença. A lista REST informa se membros novos já
	// estavam online, inclusive em conversas vazias e grupos existentes.
	app.refreshConversation(userSession)
}
