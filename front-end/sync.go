package main

import (
	"errors"
	"fmt"
	"log"
	"sort"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/events"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/wsclient"
)

// syncTimeout é o prazo para o sync.end chegar depois do pedido de sincronização.
var syncTimeout = 15 * time.Second

// startSync é chamada antes de iniciar a leitura da nova conexão. Assim o cursor é
// fotografado antes de qualquer mensagem nova chegar por ela.
func (app *App) startSync(userSession *session) {
	conversations, failure := userSession.cache.ListConversations(userSession.sessionContext)
	if failure != nil {
		log.Printf("listar conversas para sync: %v", failure)
		go userSession.queue.ResendAll(userSession.sessionContext)
		return
	}
	type position struct {
		ConversationID int64 `json:"conversation_id"`
		LastSequence   int64 `json:"last_sequence"`
	}
	positions := make([]position, 0, len(conversations))
	from := make(map[int64]int64, len(conversations))
	for _, conversation := range conversations {
		sequence, failure := userSession.cache.SyncCursor(userSession.sessionContext, conversation.ID)
		if failure != nil {
			log.Printf("ler cursor da conversa %d: %v", conversation.ID, failure)
			go userSession.queue.ResendAll(userSession.sessionContext)
			return
		}
		from[conversation.ID] = sequence
		positions = append(positions, position{ConversationID: conversation.ID, LastSequence: sequence})
	}

	userSession.syncMutex.Lock()
	userSession.syncGeneration++
	generation := userSession.syncGeneration
	userSession.syncActive = true
	userSession.syncFrom = from
	userSession.syncMessages = nil
	userSession.syncMutex.Unlock()
	// O servidor pode não mandar sync.end (fila cheia, falha ao ler o banco). Sem prazo, as mensagens ao vivo
	// ficariam presas no buffer até a próxima reconexão. completeSync confere tudo pelo REST, então encerrar antes
	// do fim do backfill não perde mensagens: o que chegar depois é tratado como mensagem ao vivo.
	time.AfterFunc(syncTimeout, func() { app.finishSyncGeneration(userSession, generation) })

	envelope, failure := wsclient.NewEnvelope("sync", map[string]any{"conversations": positions})
	if failure == nil {
		failure = userSession.wsClient.Send(envelope)
	}
	if failure != nil {
		log.Printf("pedir sync: %v", failure)
		userSession.syncMutex.Lock()
		userSession.syncActive = false
		userSession.syncMutex.Unlock()
		go userSession.queue.ResendAll(userSession.sessionContext)
	}
}

// collectSyncMessage guarda os quadros do backfill até sync.end. Devolve false fora da
// sincronização: a mensagem é ao vivo e segue para handleMessageNew.
func (app *App) collectSyncMessage(userSession *session, message api.Message) bool {
	userSession.syncMutex.Lock()
	defer userSession.syncMutex.Unlock()
	if userSession.syncActive {
		userSession.syncMessages = append(userSession.syncMessages, message)
	}
	return userSession.syncActive
}

// finishSync trata o sync.end da sincronização em andamento.
func (app *App) finishSync(userSession *session) {
	userSession.syncMutex.Lock()
	generation := userSession.syncGeneration
	userSession.syncMutex.Unlock()
	app.finishSyncGeneration(userSession, generation)
}

// finishSyncGeneration encerra a sincronização indicada, se ela ainda estiver ativa: pelo sync.end ou pelo prazo.
func (app *App) finishSyncGeneration(userSession *session, generation uint64) {
	userSession.syncMutex.Lock()
	if !userSession.syncActive || userSession.syncGeneration != generation || userSession.sessionContext.Err() != nil {
		userSession.syncMutex.Unlock()
		return
	}
	from := userSession.syncFrom
	received := userSession.syncMessages
	userSession.syncActive = false
	userSession.syncMessages = nil
	userSession.syncMutex.Unlock()
	go app.completeSync(userSession, generation, from, received)
}

func (app *App) syncIsCurrent(userSession *session, generation uint64) bool {
	userSession.syncMutex.Lock()
	current := userSession.syncGeneration == generation
	userSession.syncMutex.Unlock()
	return current && app.isCurrent(userSession) && userSession.sessionContext.Err() == nil
}

// completeSync confere via REST o intervalo que o WebSocket recuperou. O servidor
// limita o backfill a 500 mensagens por conversa, então REST completa o restante.
func (app *App) completeSync(userSession *session, generation uint64, from map[int64]int64, received []api.Message) {
	fresh, removed, failure := app.fetchConversations(userSession)
	if !app.syncIsCurrent(userSession, generation) {
		return
	}
	if errors.Is(failure, errStaleConversations) {
		// O cache mudou durante três buscas. Tentar novamente mais tarde
		// mantém o contador de não lidas e o cursor até a lista REST estar
		// estável, sem bloquear a leitura de novos eventos WebSocket.
		go func() {
			timer := time.NewTimer(200 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-userSession.sessionContext.Done():
				return
			case <-timer.C:
				if app.syncIsCurrent(userSession, generation) {
					app.completeSync(userSession, generation, from, received)
				}
			}
		}()
		return
	}
	defer func() {
		if app.syncIsCurrent(userSession, generation) {
			userSession.queue.ResendAll(userSession.sessionContext)
		}
	}()
	canAdvance := failure == nil
	if failure != nil {
		log.Printf("atualizar conversas após sync: %v", failure)
		fresh, failure = userSession.cache.ListConversations(userSession.sessionContext)
		if failure != nil {
			return
		}
	} else if app.syncIsCurrent(userSession, generation) {
		for _, conversationID := range removed {
			app.emit(events.ConversationRemoved, events.ConversationRemovedPayload{ConversationID: conversationID})
		}
	}

	buffered := make(map[int64][]api.Message)
	for _, message := range received {
		buffered[message.ConversationID] = append(buffered[message.ConversationID], message)
	}
	for _, conversation := range fresh {
		if !app.syncIsCurrent(userSession, generation) {
			return
		}
		cursor := from[conversation.ID] // conversa criada enquanto estava offline começa em zero
		messages := buffered[conversation.ID]
		complete := false
		if canAdvance {
			history, failure := app.fetchMessagesSince(userSession, conversation.ID, cursor, conversation.LastSequence)
			if failure != nil {
				log.Printf("recuperar conversa %d: %v", conversation.ID, failure)
			} else {
				messages = append(messages, history...)
				complete = true
			}
		}
		if !app.syncIsCurrent(userSession, generation) {
			return
		}
		messages = uniqueNewMessages(messages, cursor)
		if len(messages) > 0 {
			if failure := userSession.cache.SaveMessages(userSession.sessionContext, messages); failure != nil {
				log.Printf("salvar mensagens sincronizadas da conversa %d: %v", conversation.ID, failure)
				continue
			}
			if app.syncIsCurrent(userSession, generation) {
				app.emit(events.MessagesSynced, events.MessagesSyncedPayload{ConversationID: conversation.ID, Messages: messages})
			}
			// Confirma ao servidor o recebimento do que chegou enquanto estava offline.
			for index := len(messages) - 1; index >= 0; index-- {
				if messages[index].SenderID != userSession.user.ID {
					app.sendDelivered(userSession, conversation.ID, messages[index].Sequence)
					break
				}
			}
		}
		if complete {
			if failure := userSession.cache.SaveSyncCursor(userSession.sessionContext, conversation.ID, conversation.LastSequence); failure != nil {
				log.Printf("avançar cursor da conversa %d: %v", conversation.ID, failure)
			}
		}
		if app.syncIsCurrent(userSession, generation) {
			if saved, found, failure := userSession.cache.GetConversation(userSession.sessionContext, conversation.ID); failure == nil && found {
				app.emit(events.ConversationUpdated, saved)
			}
		}
	}
}

// fetchMessagesSince pagina para trás até alcançar o cursor antigo. Conferir
// toda a faixa também cobre buracos se algum quadro WebSocket foi perdido.
func (app *App) fetchMessagesSince(userSession *session, conversationID, fromSequence, toSequence int64) ([]api.Message, error) {
	if toSequence <= fromSequence {
		return nil, nil
	}
	before := int64(0)
	bySequence := make(map[int64]api.Message)
	for {
		page, failure := app.apiClient.ListMessages(userSession.sessionContext, conversationID, before, pageSize)
		if failure != nil {
			return nil, failure
		}
		if len(page) == 0 {
			break
		}
		oldest := page[0].Sequence
		if oldest <= 0 || (before > 0 && oldest >= before) {
			return nil, errors.New("paginação do histórico não avançou")
		}
		for _, message := range page {
			if message.Sequence > fromSequence && message.Sequence <= toSequence {
				message.Status = api.StatusSent
				bySequence[message.Sequence] = message
			}
		}
		if oldest <= fromSequence+1 || len(page) < pageSize {
			break
		}
		before = oldest
	}
	messages := make([]api.Message, 0, len(bySequence))
	for _, message := range bySequence {
		messages = append(messages, message)
	}
	sort.Slice(messages, func(left, right int) bool { return messages[left].Sequence < messages[right].Sequence })
	expected := fromSequence + 1
	for _, message := range messages {
		if message.Sequence != expected {
			return nil, fmt.Errorf("faltou sequência %d", expected)
		}
		expected++
	}
	if expected-1 != toSequence {
		return nil, fmt.Errorf("faltou sequência %d", expected)
	}
	return messages, nil
}

func uniqueNewMessages(messages []api.Message, after int64) []api.Message {
	bySequence := make(map[int64]api.Message)
	for _, message := range messages {
		if message.Sequence > after {
			message.Status = api.StatusSent
			bySequence[message.Sequence] = message
		}
	}
	result := make([]api.Message, 0, len(bySequence))
	for _, message := range bySequence {
		result = append(result, message)
	}
	sort.Slice(result, func(left, right int) bool { return result[left].Sequence < result[right].Sequence })
	return result
}
