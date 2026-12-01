package cache

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
)

func TestSyncCursorOnlyAdvancesAfterCompleteBackfill(test *testing.T) {
	requestContext := context.Background()
	localCache := openTest(test)
	last := newTestMessage(1, 5, 2, "five")
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{{
		ID: 1, Type: api.ConversationDirect, LastSequence: 5, LastMessage: &last,
	}}); failure != nil {
		test.Fatal(failure)
	}
	check := func(want int64) {
		test.Helper()
		got, failure := localCache.SyncCursor(requestContext, 1)
		if failure != nil || got != want {
			test.Fatalf("cursor = %d, erro = %v; queria %d", got, failure, want)
		}
	}
	check(5)
	if failure := localCache.SaveMessages(requestContext, []api.Message{newTestMessage(1, 6, 2, "six")}); failure != nil {
		test.Fatal(failure)
	}
	check(5) // Uma mensagem guardada ainda não prova que não há lacunas.
	if failure := localCache.SaveSyncCursor(requestContext, 1, 6); failure != nil {
		test.Fatal(failure)
	}
	check(6)
	if failure := localCache.SaveSyncCursor(requestContext, 1, 4); failure != nil {
		test.Fatal(failure)
	}
	check(6) // Um resultado antigo não pode fazer o cursor voltar.
}

func TestOpeningOldCacheFreezesCursorBeforeRESTRefresh(test *testing.T) {
	requestContext := context.Background()
	path := filepath.Join(test.TempDir(), "antigo.db")
	localCache, failure := Open(path)
	if failure != nil {
		test.Fatal(failure)
	}
	last := newTestMessage(1, 5, 2, "five")
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{{ID: 1, LastSequence: 5, LastMessage: &last}}); failure != nil {
		test.Fatal(failure)
	}
	localCache.Close()
	database, failure := sql.Open("sqlite", "file:"+path)
	if failure != nil {
		test.Fatal(failure)
	}
	if _, failure := database.Exec(`DROP TABLE sync_cursors`); failure != nil {
		test.Fatal(failure)
	}
	database.Close()
	localCache, failure = Open(path)
	if failure != nil {
		test.Fatal(failure)
	}
	defer localCache.Close()
	newLast := newTestMessage(1, 8, 2, "eight")
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{{ID: 1, LastSequence: 8, LastMessage: &newLast}}); failure != nil {
		test.Fatal(failure)
	}
	cursor, failure := localCache.SyncCursor(requestContext, 1)
	if failure != nil || cursor != 5 {
		test.Fatalf("cursor = %d, erro = %v; queria 5", cursor, failure)
	}
}
