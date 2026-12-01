package main

import (
	"errors"
	"log"
)

// LoadDraft lê o rascunho local da conversa para a conta que abriu a tela.
func (app *App) LoadDraft(userID, conversationID int64) (string, error) {
	userSession := app.current()
	if userSession == nil || userSession.user.ID != userID {
		return "", errNoSession
	}
	body, failure := userSession.cache.LoadDraft(userSession.sessionContext, conversationID)
	if failure != nil {
		log.Printf("ler rascunho: %v", failure)
		return "", errors.New("Não foi possível ler o rascunho salvo.")
	}
	return body, nil
}

// SaveDraft grava o texto no cache local; texto vazio remove o rascunho.
func (app *App) SaveDraft(userID, conversationID int64, body string) error {
	userSession := app.current()
	if userSession == nil || userSession.user.ID != userID {
		return errNoSession
	}
	if failure := userSession.cache.SaveDraft(userSession.sessionContext, conversationID, body); failure != nil {
		log.Printf("salvar rascunho: %v", failure)
		return errors.New("Não foi possível salvar o rascunho.")
	}
	return nil
}
