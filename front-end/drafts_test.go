package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/cache"
)

func TestDraftMethodsStayInTheLoggedInAccount(test *testing.T) {
	requestContext := context.Background()
	localCache, failure := cache.Open(filepath.Join(test.TempDir(), "ana.db"))
	if failure != nil {
		test.Fatal(failure)
	}
	defer localCache.Close()
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{{ID: 1, Type: api.ConversationDirect}}); failure != nil {
		test.Fatal(failure)
	}
	app := &App{session: &session{user: api.User{ID: 1}, cache: localCache, sessionContext: requestContext}}

	if failure := app.SaveDraft(1, 1, "mensagem da Ana"); failure != nil {
		test.Fatal(failure)
	}
	if got, failure := app.LoadDraft(1, 1); failure != nil || got != "mensagem da Ana" {
		test.Fatalf("rascunho da Ana = %q, erro = %v", got, failure)
	}
	if failure := app.SaveDraft(2, 1, "mensagem de outra conta"); failure == nil {
		test.Fatal("outra conta alterou o rascunho")
	}
	if _, failure := app.LoadDraft(2, 1); failure == nil {
		test.Fatal("outra conta leu o rascunho")
	}
	if got, failure := app.LoadDraft(1, 1); failure != nil || got != "mensagem da Ana" {
		test.Fatalf("rascunho da Ana mudou = %q, erro = %v", got, failure)
	}
}
