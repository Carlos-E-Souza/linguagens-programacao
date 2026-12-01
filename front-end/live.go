package main

import (
	"encoding/json"
	"log"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/events"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/wsclient"
)

// maxGapRounds limita quantas vezes fillGap repete a busca quando continuam chegando mensagens além do trecho.
const maxGapRounds = 3

// MarkAsRead registra localmente que a conversa foi lida até upToSequence e envia message.read. Sem conexão, só o
// cache muda: a interface chama de novo quando a conversa volta a ter não lidas.
func (app *App) MarkAsRead(conversationID, upToSequence int64) error {
	userSession := app.current()
	if userSession == nil {
		return errNoSession
	}
	if upToSequence <= 0 {
		return nil
	}
	if failure := userSession.cache.MarkRead(userSession.sessionContext, conversationID, userSession.user.ID, upToSequence); failure != nil {
		log.Printf("marcar como lida: %v", failure)
	}
	app.send(userSession, "message.read", map[string]any{"conversation_id": conversationID, "up_to_sequence": upToSequence})
	app.emitConversation(userSession, conversationID)
	return nil
}

// handleMessageNew trata uma mensagem recebida. Durante a sincronização ela fica com o backfill (Fase 8); fora
// dela é gravada, repassada à interface e confirmada ao servidor com message.delivered.
func (app *App) handleMessageNew(userSession *session, data json.RawMessage) {
	var message api.Message
	if failure := json.Unmarshal(data, &message); failure != nil || message.ConversationID <= 0 || message.Sequence <= 0 || message.ClientID == "" {
		log.Printf("message.new inválida: %s", data)
		return
	}
	message.Status = api.StatusSent
	if app.collectSyncMessage(userSession, message) {
		return
	}

	if _, found, failure := userSession.cache.GetConversation(userSession.sessionContext, message.ConversationID); failure != nil || !found {
		// Conversa nova (alguém criou com este usuário): a lista do servidor traz a conversa e a última mensagem.
		if failure == nil {
			cached, _ := userSession.cache.ListConversations(userSession.sessionContext)
			go app.refreshConversations(userSession, cached)
		}
		return
	}
	if _, failure := userSession.cache.SaveReceived(userSession.sessionContext, []api.Message{message}, userSession.user.ID); failure != nil {
		log.Printf("salvar mensagem recebida: %v", failure)
		return
	}
	isOwnMessage := message.SenderID == userSession.user.ID
	// Sem buraco desde o cursor, a mensagem ao vivo também avança a sincronização. Com buraco (algum quadro se
	// perdeu), o trecho que falta é buscado pelo REST na hora, sem esperar a próxima reconexão.
	if cursor, failure := userSession.cache.SyncCursor(userSession.sessionContext, message.ConversationID); failure == nil {
		if message.Sequence == cursor+1 {
			if failure := userSession.cache.SaveSyncCursor(userSession.sessionContext, message.ConversationID, message.Sequence); failure != nil {
				log.Printf("avançar cursor: %v", failure)
			}
		} else if message.Sequence > cursor+1 {
			go app.fillGap(userSession, message.ConversationID)
		}
	}

	if !app.isCurrent(userSession) {
		return
	}
	if saved, found, failure := userSession.cache.GetMessage(userSession.sessionContext, message.ClientID); failure == nil && found && saved.SenderID == message.SenderID {
		message = saved
	}
	app.emit(events.MessageNew, message)
	app.emitConversation(userSession, message.ConversationID)
	if !isOwnMessage {
		app.sendDelivered(userSession, message.ConversationID, message.Sequence)
	}
}

// fillGap busca pelo REST as mensagens entre o cursor de sincronização e a última sequência conhecida da conversa,
// repetindo enquanto chegarem mensagens novas além do trecho buscado. Uma busca por conversa de cada vez; durante a
// sincronização não faz nada, porque completeSync confere a mesma faixa. Se falhar, a próxima sincronização cobre.
func (app *App) fillGap(userSession *session, conversationID int64) {
	userSession.gapMutex.Lock()
	if userSession.gapFilling == nil {
		userSession.gapFilling = make(map[int64]bool)
	}
	if userSession.gapFilling[conversationID] {
		userSession.gapMutex.Unlock()
		return
	}
	userSession.gapFilling[conversationID] = true
	userSession.gapMutex.Unlock()
	defer func() {
		userSession.gapMutex.Lock()
		delete(userSession.gapFilling, conversationID)
		userSession.gapMutex.Unlock()
	}()

	for attempt := 0; attempt < maxGapRounds && app.isCurrent(userSession) && userSession.sessionContext.Err() == nil; attempt++ {
		userSession.syncMutex.Lock()
		syncing := userSession.syncActive
		userSession.syncMutex.Unlock()
		if syncing {
			return
		}
		cursor, failure := userSession.cache.SyncCursor(userSession.sessionContext, conversationID)
		if failure != nil {
			return
		}
		last, failure := userSession.cache.LastSequence(userSession.sessionContext, conversationID)
		if failure != nil || last <= cursor {
			return
		}
		messages, failure := app.fetchMessagesSince(userSession, conversationID, cursor, last)
		if failure != nil {
			if userSession.sessionContext.Err() == nil {
				log.Printf("buscar buraco da conversa %d: %v", conversationID, failure)
			}
			return
		}
		if _, failure := userSession.cache.SaveReceived(userSession.sessionContext, messages, userSession.user.ID); failure != nil {
			log.Printf("salvar buraco da conversa %d: %v", conversationID, failure)
			return
		}
		if failure := userSession.cache.SaveSyncCursor(userSession.sessionContext, conversationID, last); failure != nil {
			log.Printf("avançar cursor da conversa %d: %v", conversationID, failure)
			return
		}
		if !app.isCurrent(userSession) {
			return
		}
		app.emit(events.MessagesSynced, events.MessagesSyncedPayload{ConversationID: conversationID, Messages: messages})
		app.emitConversation(userSession, conversationID)
		for index := len(messages) - 1; index >= 0; index-- {
			if messages[index].SenderID != userSession.user.ID {
				app.sendDelivered(userSession, conversationID, messages[index].Sequence)
				break
			}
		}
	}
}

// handleMessageStatus aplica a confirmação de entrega ou leitura de um membro. Para as mensagens próprias, a
// interface recebe message:status com a posição que todos os outros membros já alcançaram (em grupos, entregue
// ou lida só quando todos confirmaram). O servidor não envia ao usuário as próprias confirmações.
func (app *App) handleMessageStatus(userSession *session, data json.RawMessage) {
	var status events.MessageStatusPayload
	if failure := json.Unmarshal(data, &status); failure != nil || status.ConversationID <= 0 ||
		(status.Status != api.StatusDelivered && status.Status != api.StatusRead) {
		log.Printf("message.status inválido: %s", data)
		return
	}
	receipts, failure := userSession.cache.ApplyReceipt(userSession.sessionContext, status.ConversationID, status.UserID, status.UpToSequence, status.Status)
	if failure != nil {
		log.Printf("aplicar confirmação: %v", failure)
		return
	}
	if !app.isCurrent(userSession) {
		return
	}
	for _, step := range []struct {
		status string
		upTo   int64
	}{{api.StatusDelivered, receipts.Delivered}, {api.StatusRead, receipts.Read}} {
		if step.upTo > 0 {
			app.emit(events.MessageStatus, events.MessageStatusPayload{ConversationID: status.ConversationID,
				UserID: status.UserID, UpToSequence: step.upTo, Status: step.status})
		}
	}
	app.emitConversation(userSession, status.ConversationID)
}

// handlePresence atualiza o indicador online do contato no cache e na interface.
func (app *App) handlePresence(userSession *session, data json.RawMessage) {
	var presence events.PresencePayload
	if failure := json.Unmarshal(data, &presence); failure != nil || presence.UserID <= 0 {
		log.Printf("presence inválido: %s", data)
		return
	}
	if failure := userSession.cache.SetPresence(userSession.sessionContext, presence.UserID, presence.Online); failure != nil {
		log.Printf("%v", failure)
	}
	if app.isCurrent(userSession) {
		app.emit(events.Presence, presence)
	}
}

// sendDelivered confirma ao servidor o recebimento até a sequência informada.
func (app *App) sendDelivered(userSession *session, conversationID, upTo int64) {
	app.send(userSession, "message.delivered", map[string]any{"conversation_id": conversationID, "up_to_sequence": upTo})
}

// send envia um envelope sem garantia de entrega: confirmações perdidas numa queda não voltam para a fila (a
// leitura é reenviada pela interface e a entrega pela sincronização seguinte).
func (app *App) send(userSession *session, kind string, data any) {
	if userSession.wsClient == nil {
		return
	}
	envelope, failure := wsclient.NewEnvelope(kind, data)
	if failure == nil {
		failure = userSession.wsClient.Send(envelope)
	}
	if failure != nil && failure != wsclient.ErrNotConnected {
		log.Printf("enviar %s: %v", kind, failure)
	}
}

// emitConversation manda a conversa do cache (membros, prévia e não lidas) para a interface.
func (app *App) emitConversation(userSession *session, conversationID int64) {
	if !app.isCurrent(userSession) {
		return
	}
	if conversation, found, failure := userSession.cache.GetConversation(userSession.sessionContext, conversationID); failure == nil && found {
		app.emit(events.ConversationUpdated, conversation)
	}
}
