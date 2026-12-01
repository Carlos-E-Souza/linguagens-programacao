package cache

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
)

func TestDraftPersistsAfterReopeningCache(test *testing.T) {
	requestContext := context.Background()
	path := filepath.Join(test.TempDir(), "ana.db")
	localCache, failure := Open(path)
	if failure != nil {
		test.Fatal(failure)
	}
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{
		{ID: 1, Type: api.ConversationDirect},
		{ID: 2, Type: api.ConversationDirect},
	}); failure != nil {
		test.Fatal(failure)
	}
	if failure := localCache.SaveDraft(requestContext, 1, "Olá, Bruno!\nAté amanhã."); failure != nil {
		test.Fatal(failure)
	}
	if failure := localCache.SaveDraft(requestContext, 2, "Outro assunto"); failure != nil {
		test.Fatal(failure)
	}
	if failure := localCache.Close(); failure != nil {
		test.Fatal(failure)
	}

	localCache, failure = Open(path)
	if failure != nil {
		test.Fatal(failure)
	}
	defer localCache.Close()
	got, failure := localCache.LoadDraft(requestContext, 1)
	if failure != nil || got != "Olá, Bruno!\nAté amanhã." {
		test.Fatalf("rascunho após reabrir = %q, erro = %v", got, failure)
	}
	if failure := localCache.SaveDraft(requestContext, 1, ""); failure != nil {
		test.Fatal(failure)
	}
	if got, failure := localCache.LoadDraft(requestContext, 1); failure != nil || got != "" {
		test.Fatalf("rascunho apagado = %q, erro = %v", got, failure)
	}
	if got, failure := localCache.LoadDraft(requestContext, 2); failure != nil || got != "Outro assunto" {
		test.Fatalf("rascunho da outra conversa = %q, erro = %v", got, failure)
	}
}
