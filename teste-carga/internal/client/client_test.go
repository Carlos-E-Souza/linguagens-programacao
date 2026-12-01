package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Carlos-E-Souza/linguagens-programacao/teste-carga/internal/metrics"
	"github.com/Carlos-E-Souza/linguagens-programacao/teste-carga/internal/protocol"
)

func TestWSURL(test *testing.T) {
	cases := map[string]string{
		"http://h:8080":  "ws://h:8080/ws",
		"https://h":      "wss://h/ws",
		"http://h:8080/": "ws://h:8080/ws",
	}
	for input, want := range cases {
		got, failure := WSURL(input)
		if failure != nil || got != want {
			test.Fatalf("WSURL(%q) = %q, %v; esperado %q", input, got, failure, want)
		}
	}
	if _, failure := WSURL("ftp://h"); failure == nil {
		test.Fatal("esperava erro para ftp://")
	}
}

// request guarda o que o servidor falso recebeu.
type request struct {
	method, path, authorization string
	body                        map[string]any
}

func fakeREST(test *testing.T, status int, reply string) (*REST, *request) {
	test.Helper()
	got := &request{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, httpRequest *http.Request) {
		got.method, got.path, got.authorization = httpRequest.Method, httpRequest.URL.Path, httpRequest.Header.Get("Authorization")
		_ = json.NewDecoder(httpRequest.Body).Decode(&got.body)
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)
		_, _ = writer.Write([]byte(reply))
	}))
	test.Cleanup(server.Close)
	return &REST{BaseURL: server.URL, HTTP: server.Client()}, got
}

func TestRESTFlow(test *testing.T) {
	requestContext := context.Background()

	restClient, got := fakeREST(test, http.StatusCreated, `{"id":7,"username":"carga_u000"}`)
	created, failure := restClient.EnsureUser(requestContext, "carga_u000", "carga-senha-123")
	if failure != nil || !created {
		test.Fatalf("EnsureUser = %v, %v", created, failure)
	}
	if got.method != "POST" || got.path != "/api/auth/register" || got.body["username"] != "carga_u000" ||
		got.body["display_name"] != "carga_u000" || got.body["password"] != "carga-senha-123" {
		test.Fatalf("register inesperado: %+v", got)
	}

	restClient, got = fakeREST(test, http.StatusOK, `{"token":"t","user":{"id":7}}`)
	token, userID, failure := restClient.Login(requestContext, "carga_u000", "carga-senha-123")
	if failure != nil || token != "t" || userID != 7 {
		test.Fatalf("Login = %q, %d, %v", token, userID, failure)
	}
	if got.method != "POST" || got.path != "/api/auth/login" || got.body["username"] != "carga_u000" {
		test.Fatalf("login inesperado: %+v", got)
	}

	restClient, got = fakeREST(test, http.StatusCreated, `{"id":9}`)
	conversationID, failure := restClient.CreateConversation(requestContext, "t", "group", "carga_g00", []int64{2, 3})
	if failure != nil || conversationID != 9 {
		test.Fatalf("CreateConversation = %d, %v", conversationID, failure)
	}
	if got.path != "/api/conversations" || got.authorization != "Bearer t" || got.body["type"] != "group" || got.body["name"] != "carga_g00" {
		test.Fatalf("create inesperado: %+v", got)
	}
	if members, _ := got.body["members"].([]any); len(members) != 2 {
		test.Fatalf("members = %v", got.body["members"])
	}

	restClient, got = fakeREST(test, http.StatusOK, `[{"id":9,"type":"group","name":"carga_g00","members":[{"user_id":1},{"user_id":2}]}]`)
	list, failure := restClient.ListConversations(requestContext, "t")
	if failure != nil || len(list) != 1 || list[0].Name != "carga_g00" || len(list[0].Members) != 2 || list[0].Members[1].UserID != 2 {
		test.Fatalf("ListConversations = %+v, %v", list, failure)
	}
	if got.method != "GET" || got.authorization != "Bearer t" {
		test.Fatalf("list inesperado: %+v", got)
	}
}

func TestEnsureUserExisting(test *testing.T) {
	restClient, _ := fakeREST(test, http.StatusConflict, `{"code":"username_taken","message":"x"}`)
	created, failure := restClient.EnsureUser(context.Background(), "carga_u000", "carga-senha-123")
	if failure != nil || created {
		test.Fatalf("EnsureUser com usuário existente = %v, %v", created, failure)
	}

	restClient, _ = fakeREST(test, http.StatusConflict, `{"code":"other","message":"x"}`)
	if _, failure := restClient.EnsureUser(context.Background(), "carga_u000", "carga-senha-123"); failure == nil {
		test.Fatal("409 com outro código deveria ser erro")
	}
}

func TestRESTErrorStatus(test *testing.T) {
	restClient, _ := fakeREST(test, http.StatusInternalServerError, `{"code":"internal_error","message":"x"}`)
	_, _, failure := restClient.Login(context.Background(), "a", "b")
	if failure == nil || !strings.Contains(failure.Error(), "500") {
		test.Fatalf("erro = %v, esperado contendo 500", failure)
	}
}

func remote(conversationID int64, kind, name string, members ...int64) RemoteConversation {
	remoteConversation := RemoteConversation{ID: conversationID, Type: kind, Name: name}
	for _, memberID := range members {
		remoteConversation.Members = append(remoteConversation.Members, RemoteMember{UserID: memberID})
	}
	return remoteConversation
}

func TestEnsureGroupReuse(test *testing.T) {
	existing := []RemoteConversation{
		remote(4, "direct", "", 1, 2),
		remote(9, "group", "carga_g00", 3, 1, 2),
	}
	conversationID, found, failure := EnsureGroup(existing, "carga_g00", []int64{1, 2, 3})
	if failure != nil || !found || conversationID != 9 {
		test.Fatalf("EnsureGroup = %d, %v, %v", conversationID, found, failure)
	}
	_, found, failure = EnsureGroup(existing, "carga_g01", []int64{1, 2, 3})
	if failure != nil || found {
		test.Fatalf("grupo inexistente: found=%v err=%v", found, failure)
	}
}

func TestEnsureGroupMismatch(test *testing.T) {
	existing := []RemoteConversation{remote(9, "group", "carga_g00", 1, 2, 3)}
	_, _, failure := EnsureGroup(existing, "carga_g00", []int64{1, 2, 4})
	if !errors.Is(failure, ErrGroupMismatch) {
		test.Fatalf("erro = %v, esperado ErrGroupMismatch", failure)
	}
}

// fakeWS responde a cada message.send com ack e message.new (de outro
// remetente) e guarda os recibos recebidos.
type fakeWS struct {
	mutex         sync.Mutex
	authorization string
	receipts      []protocol.Envelope
	shutdown      bool
}

func (fakeServer *fakeWS) handler(test *testing.T) http.HandlerFunc {
	return func(writer http.ResponseWriter, httpRequest *http.Request) {
		fakeServer.mutex.Lock()
		fakeServer.authorization = httpRequest.Header.Get("Authorization")
		shutdown := fakeServer.shutdown
		fakeServer.mutex.Unlock()
		connection, failure := websocket.Accept(writer, httpRequest, nil)
		if failure != nil {
			test.Errorf("accept: %v", failure)
			return
		}
		defer connection.CloseNow()
		requestContext := httpRequest.Context()
		if shutdown {
			_ = writeEnvelope(requestContext, connection, protocol.TypeServerShutdown, nil)
			time.Sleep(50 * time.Millisecond)
			return
		}
		for {
			_, data, failure := connection.Read(requestContext)
			if failure != nil {
				return
			}
			var envelope protocol.Envelope
			_ = json.Unmarshal(data, &envelope)
			switch envelope.Type {
			case protocol.TypeMessageSend:
				var sendPayload protocol.SendPayload
				_ = json.Unmarshal(envelope.Data, &sendPayload)
				_ = writeEnvelope(requestContext, connection, protocol.TypeMessageAck, protocol.AckPayload{ClientID: sendPayload.ClientID, ID: 1, ConversationID: sendPayload.ConversationID, Sequence: 3})
				_ = writeEnvelope(requestContext, connection, protocol.TypeMessageNew, protocol.Message{ID: 2, ConversationID: sendPayload.ConversationID, Sequence: 4, SenderID: 99, ClientID: "outro"})
			case protocol.TypeMessageDelivered, protocol.TypeMessageRead:
				fakeServer.mutex.Lock()
				fakeServer.receipts = append(fakeServer.receipts, envelope)
				fakeServer.mutex.Unlock()
			}
		}
	}
}

func writeEnvelope(requestContext context.Context, connection *websocket.Conn, kind string, payload any) error {
	envelope, failure := protocol.NewEnvelope(kind, payload)
	if failure != nil {
		return failure
	}
	data, _ := json.Marshal(envelope)
	return connection.Write(requestContext, websocket.MessageText, data)
}

func eventually(test *testing.T, condition func() bool) {
	test.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	test.Fatal("condição não atingida em 2s")
}

func TestUserSendAndReceive(test *testing.T) {
	fakeServer := &fakeWS{}
	server := httptest.NewServer(fakeServer.handler(test))
	defer server.Close()
	wsURL, _ := WSURL(server.URL)

	recorder := metrics.NewRecorder(time.Now())
	user := &User{ID: 1, Token: "tok"}
	requestContext := context.Background()
	if failure := user.Connect(requestContext, wsURL, recorder, true); failure != nil {
		test.Fatalf("Connect: %v", failure)
	}
	defer user.Close()

	conversation := UserConversation{ID: 3, Kind: "group", Recipients: []int64{2}}
	if failure := user.Send(requestContext, conversation, recorder); failure != nil {
		test.Fatalf("Send: %v", failure)
	}

	eventually(test, func() bool {
		fakeServer.mutex.Lock()
		defer fakeServer.mutex.Unlock()
		return len(fakeServer.receipts) == 2
	})
	fakeServer.mutex.Lock()
	if fakeServer.authorization != "Bearer tok" {
		test.Fatalf("Authorization = %q", fakeServer.authorization)
	}
	types := []string{fakeServer.receipts[0].Type, fakeServer.receipts[1].Type}
	var receipt protocol.ReceiptPayload
	_ = json.Unmarshal(fakeServer.receipts[1].Data, &receipt)
	fakeServer.mutex.Unlock()
	if types[0] != protocol.TypeMessageDelivered || types[1] != protocol.TypeMessageRead {
		test.Fatalf("recibos = %v", types)
	}
	if receipt.ConversationID != 3 || receipt.UpToSequence != 4 {
		test.Fatalf("recibo inesperado: %+v", receipt)
	}

	summary := recorder.Finalize()
	if summary.Sent != 1 || summary.Acked != 1 || summary.Disconnects != 0 {
		test.Fatalf("resumo inesperado: %+v", summary)
	}
}

func TestUserWithoutReceipts(test *testing.T) {
	fakeServer := &fakeWS{}
	server := httptest.NewServer(fakeServer.handler(test))
	defer server.Close()
	wsURL, _ := WSURL(server.URL)

	recorder := metrics.NewRecorder(time.Now())
	user := &User{ID: 1, Token: "tok"}
	if failure := user.Connect(context.Background(), wsURL, recorder, false); failure != nil {
		test.Fatalf("Connect: %v", failure)
	}
	_ = user.Send(context.Background(), UserConversation{ID: 3, Kind: "direct", Recipients: []int64{2}}, recorder)
	eventually(test, func() bool { return recorder.Finalize().Acked == 1 })
	time.Sleep(50 * time.Millisecond)
	user.Close()
	fakeServer.mutex.Lock()
	defer fakeServer.mutex.Unlock()
	if len(fakeServer.receipts) != 0 {
		test.Fatalf("recibos enviados com receipts=false: %d", len(fakeServer.receipts))
	}
	if disconnects := recorder.Finalize().Disconnects; disconnects != 0 {
		test.Fatalf("Close contou desconexão: %d", disconnects)
	}
}

func TestUserServerShutdown(test *testing.T) {
	fakeServer := &fakeWS{shutdown: true}
	server := httptest.NewServer(fakeServer.handler(test))
	defer server.Close()
	wsURL, _ := WSURL(server.URL)

	recorder := metrics.NewRecorder(time.Now())
	user := &User{ID: 1, Token: "tok"}
	if failure := user.Connect(context.Background(), wsURL, recorder, true); failure != nil {
		test.Fatalf("Connect: %v", failure)
	}
	defer user.Close()
	eventually(test, func() bool { return recorder.Finalize().Disconnects == 1 })
	time.Sleep(100 * time.Millisecond)
	if disconnects := recorder.Finalize().Disconnects; disconnects != 1 {
		test.Fatalf("desconexões = %d, esperado 1", disconnects)
	}
}

// burstWS manda n message.new seguidas na mesma conversa (de outro
// remetente) e guarda os recibos que chegam.
func burstWS(test *testing.T, count int, fakeServer *fakeWS) http.HandlerFunc {
	return func(writer http.ResponseWriter, httpRequest *http.Request) {
		connection, failure := websocket.Accept(writer, httpRequest, nil)
		if failure != nil {
			test.Errorf("accept: %v", failure)
			return
		}
		defer connection.CloseNow()
		requestContext := httpRequest.Context()
		go func() {
			for index := 1; index <= count; index++ {
				_ = writeEnvelope(requestContext, connection, protocol.TypeMessageNew, protocol.Message{ID: int64(index), ConversationID: 3, Sequence: int64(index), SenderID: 99, ClientID: "x"})
			}
		}()
		for {
			_, data, failure := connection.Read(requestContext)
			if failure != nil {
				return
			}
			var envelope protocol.Envelope
			_ = json.Unmarshal(data, &envelope)
			fakeServer.mutex.Lock()
			fakeServer.receipts = append(fakeServer.receipts, envelope)
			fakeServer.mutex.Unlock()
		}
	}
}

// Recibos são cumulativos: o cliente agrupa e manda só o maior sequence, em
// vez de escrever dois frames por mensagem dentro do leitor.
func TestReceiptsCoalesced(test *testing.T) {
	fakeServer := &fakeWS{}
	server := httptest.NewServer(burstWS(test, 200, fakeServer))
	defer server.Close()
	wsURL, _ := WSURL(server.URL)

	recorder := metrics.NewRecorder(time.Now())
	user := &User{ID: 1, Token: "tok"}
	if failure := user.Connect(context.Background(), wsURL, recorder, true); failure != nil {
		test.Fatalf("Connect: %v", failure)
	}
	defer user.Close()

	lastRead := func() int64 {
		fakeServer.mutex.Lock()
		defer fakeServer.mutex.Unlock()
		var last int64
		for _, envelope := range fakeServer.receipts {
			if envelope.Type == protocol.TypeMessageRead {
				var receipt protocol.ReceiptPayload
				_ = json.Unmarshal(envelope.Data, &receipt)
				last = max(last, receipt.UpToSequence)
			}
		}
		return last
	}
	eventually(test, func() bool { return lastRead() == 200 })
	fakeServer.mutex.Lock()
	frames := len(fakeServer.receipts)
	fakeServer.mutex.Unlock()
	if frames >= 400 {
		test.Fatalf("%d frames de recibo para 200 mensagens; esperado agrupamento", frames)
	}
}

// Um contexto já cancelado não pode derrubar a conexão nem registrar envio.
func TestSendWithCanceledContext(test *testing.T) {
	fakeServer := &fakeWS{}
	server := httptest.NewServer(fakeServer.handler(test))
	defer server.Close()
	wsURL, _ := WSURL(server.URL)

	recorder := metrics.NewRecorder(time.Now())
	user := &User{ID: 1, Token: "tok"}
	if failure := user.Connect(context.Background(), wsURL, recorder, false); failure != nil {
		test.Fatalf("Connect: %v", failure)
	}
	defer user.Close()

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	conversation := UserConversation{ID: 3, Kind: "direct", Recipients: []int64{2}}
	for index := 0; index < 20; index++ {
		if failure := user.Send(canceled, conversation, recorder); failure == nil {
			test.Fatal("Send com contexto cancelado deveria falhar")
		}
	}
	if failure := user.Send(context.Background(), conversation, recorder); failure != nil {
		test.Fatalf("conexão caiu após envios cancelados: %v", failure)
	}
	eventually(test, func() bool { return recorder.Finalize().Acked == 1 })
	if summary := recorder.Finalize(); summary.Sent != 1 || summary.Disconnects != 0 {
		test.Fatalf("resumo inesperado: %+v", summary)
	}
}
