package httputil

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/auth"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/config"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/db"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/models"
	"golang.org/x/crypto/bcrypt"
)

// apiFixture junta um servidor de teste em execução com suas dependências.
type apiFixture struct {
	test    *testing.T
	server  *Server
	handler http.Handler
	store   *db.Store
	issuer  *auth.TokenIssuer
}

// newFixture monta um servidor sobre um banco temporário já migrado.
// O bcrypt roda com o custo mais barato para a suíte continuar rápida.
func newFixture(test *testing.T) *apiFixture {
	test.Helper()

	handle, failure := db.Open(context.Background(), filepath.Join(test.TempDir(), "api.db"))
	if failure != nil {
		test.Fatalf("db.Open() failed: %v", failure)
	}
	test.Cleanup(func() { handle.Close() })

	if failure := db.Migrate(context.Background(), handle); failure != nil {
		test.Fatalf("db.Migrate() failed: %v", failure)
	}

	configuration := config.Config{
		ServerAddress:     ":0",
		JWTSecret:         "test-secret",
		TokenExpiry:       time.Hour,
		MessageLimitChars: 4000,
	}

	store := db.NewStore(handle)
	hasher := auth.NewHasher(bcrypt.MinCost)
	issuer, failure := auth.NewTokenIssuer(configuration.JWTSecret, configuration.TokenExpiry)
	if failure != nil {
		test.Fatalf("NewTokenIssuer() failed: %v", failure)
	}

	server := NewServer(configuration, store, hasher, issuer)

	return &apiFixture{
		test:    test,
		server:  server,
		handler: server.Routes(),
		store:   store,
		issuer:  issuer,
	}
}

// do executa uma requisição contra a fixture e devolve o recorder.
func (fixture *apiFixture) do(method, path, token string, body any) *httptest.ResponseRecorder {
	fixture.test.Helper()

	var reader *bytes.Reader
	if body != nil {
		encoded, failure := json.Marshal(body)
		if failure != nil {
			fixture.test.Fatalf("marshal request body: %v", failure)
		}
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}

	request := httptest.NewRequest(method, path, reader)
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}

	recorder := httptest.NewRecorder()
	fixture.handler.ServeHTTP(recorder, request)

	return recorder
}

// register cria uma conta pela API e a devolve.
func (fixture *apiFixture) register(username string) models.User {
	fixture.test.Helper()

	recorder := fixture.do(http.MethodPost, "/api/auth/register", "", registerRequest{
		Username:    username,
		DisplayName: "Display " + username,
		Password:    "password123",
	})
	if recorder.Code != http.StatusCreated {
		fixture.test.Fatalf("register(%q) status = %d, body = %s", username, recorder.Code, recorder.Body)
	}

	var user models.User
	if failure := json.Unmarshal(recorder.Body.Bytes(), &user); failure != nil {
		fixture.test.Fatalf("decode user: %v", failure)
	}
	return user
}

// login autentica e devolve o token.
func (fixture *apiFixture) login(username string) string {
	fixture.test.Helper()

	recorder := fixture.do(http.MethodPost, "/api/auth/login", "", loginRequest{
		Username: username,
		Password: "password123",
	})
	if recorder.Code != http.StatusOK {
		fixture.test.Fatalf("login(%q) status = %d, body = %s", username, recorder.Code, recorder.Body)
	}

	var response loginResponse
	if failure := json.Unmarshal(recorder.Body.Bytes(), &response); failure != nil {
		fixture.test.Fatalf("decode login response: %v", failure)
	}
	return response.Token
}

func TestHealth(test *testing.T) {
	fixture := newFixture(test)

	recorder := fixture.do(http.MethodGet, "/api/health", "", nil)
	if got, want := recorder.Code, http.StatusOK; got != want {
		test.Fatalf("status: got %d, want %d", got, want)
	}
}

func TestRegisterAndLogin(test *testing.T) {
	fixture := newFixture(test)

	user := fixture.register("gabriel")
	if user.ID == 0 {
		test.Fatal("expected a non-zero user id")
	}

	// A resposta nunca pode trazer o hash.
	if bytes.Contains(fixture.do(http.MethodGet, "/api/health", "", nil).Body.Bytes(), []byte("password_hash")) {
		test.Error("health response leaked a password hash key")
	}

	recorder := fixture.do(http.MethodPost, "/api/auth/login", "", loginRequest{
		Username: "gabriel", Password: "password123",
	})
	if got, want := recorder.Code, http.StatusOK; got != want {
		test.Fatalf("login status: got %d, want %d (%s)", got, want, recorder.Body)
	}

	var response loginResponse
	if failure := json.Unmarshal(recorder.Body.Bytes(), &response); failure != nil {
		test.Fatalf("decode login response: %v", failure)
	}
	if response.Token == "" {
		test.Error("login returned an empty token")
	}
	if response.User.PasswordHash != "" {
		test.Error("login response exposed the password hash")
	}
}

func TestRegisterValidation(test *testing.T) {
	fixture := newFixture(test)

	cases := []struct {
		name string
		body registerRequest
		want int
	}{
		{"short username", registerRequest{Username: "ab", DisplayName: "X", Password: "password123"}, http.StatusBadRequest},
		{"invalid characters", registerRequest{Username: "gab riel!", DisplayName: "X", Password: "password123"}, http.StatusBadRequest},
		{"empty display name", registerRequest{Username: "gabriel", DisplayName: "", Password: "password123"}, http.StatusBadRequest},
		{"short password", registerRequest{Username: "gabriel", DisplayName: "X", Password: "short"}, http.StatusBadRequest},
	}

	for _, testCase := range cases {
		test.Run(testCase.name, func(test *testing.T) {
			recorder := fixture.do(http.MethodPost, "/api/auth/register", "", testCase.body)
			if got := recorder.Code; got != testCase.want {
				test.Errorf("status: got %d, want %d (%s)", got, testCase.want, recorder.Body)
			}
		})
	}
}

// TestRegisterNormalizesUsername documenta que um username com maiúsculas
// é convertido para minúsculas em vez de rejeitado, então o usuário pode
// digitar "Gabriel" e ainda entrar como "gabriel". A detecção de
// duplicatas passa então a ignorar maiúsculas, o que a segunda metade
// deste teste cobre.
func TestRegisterNormalizesUsername(test *testing.T) {
	fixture := newFixture(test)

	recorder := fixture.do(http.MethodPost, "/api/auth/register", "", registerRequest{
		Username: "Gabriel", DisplayName: "Gabriel", Password: "password123",
	})
	if got, want := recorder.Code, http.StatusCreated; got != want {
		test.Fatalf("status: got %d, want %d (%s)", got, want, recorder.Body)
	}

	var user models.User
	if failure := json.Unmarshal(recorder.Body.Bytes(), &user); failure != nil {
		test.Fatalf("decode user: %v", failure)
	}
	if got, want := user.Username, "gabriel"; got != want {
		test.Errorf("username: got %q, want %q", got, want)
	}

	// Cadastrar a outra grafia agora precisa colidir.
	recorder = fixture.do(http.MethodPost, "/api/auth/register", "", registerRequest{
		Username: "GABRIEL", DisplayName: "Other", Password: "password123",
	})
	if got, want := recorder.Code, http.StatusConflict; got != want {
		test.Errorf("duplicate status: got %d, want %d (%s)", got, want, recorder.Body)
	}
}

func TestRegisterDuplicateUsername(test *testing.T) {
	fixture := newFixture(test)
	fixture.register("gabriel")

	recorder := fixture.do(http.MethodPost, "/api/auth/register", "", registerRequest{
		Username: "gabriel", DisplayName: "Other", Password: "password123",
	})
	if got, want := recorder.Code, http.StatusConflict; got != want {
		test.Errorf("status: got %d, want %d (%s)", got, want, recorder.Body)
	}
}

func TestLoginWrongPassword(test *testing.T) {
	fixture := newFixture(test)
	fixture.register("gabriel")

	recorder := fixture.do(http.MethodPost, "/api/auth/login", "", loginRequest{
		Username: "gabriel", Password: "wrong-password",
	})
	if got, want := recorder.Code, http.StatusUnauthorized; got != want {
		test.Errorf("status: got %d, want %d", got, want)
	}
}

// TestLoginUnknownUserMatchesWrongPassword mantém os dois modos de falha
// indistinguíveis para que as contas não possam ser enumeradas.
func TestLoginUnknownUserMatchesWrongPassword(test *testing.T) {
	fixture := newFixture(test)
	fixture.register("gabriel")

	unknown := fixture.do(http.MethodPost, "/api/auth/login", "", loginRequest{
		Username: "nobody", Password: "password123",
	})
	wrong := fixture.do(http.MethodPost, "/api/auth/login", "", loginRequest{
		Username: "gabriel", Password: "wrong-password",
	})

	if unknown.Code != wrong.Code {
		test.Errorf("status differs: unknown user %d, wrong password %d", unknown.Code, wrong.Code)
	}
	if unknown.Body.String() != wrong.Body.String() {
		test.Errorf("body differs:\n unknown user: %s\n wrong password: %s", unknown.Body, wrong.Body)
	}
}

func TestProtectedRoutesRequireToken(test *testing.T) {
	fixture := newFixture(test)

	paths := []struct{ method, path string }{
		{http.MethodGet, "/api/users"},
		{http.MethodGet, "/api/conversations"},
		{http.MethodPost, "/api/conversations"},
		{http.MethodGet, "/api/conversations/1/messages"},
	}

	for _, route := range paths {
		test.Run(route.method+" "+route.path, func(test *testing.T) {
			recorder := fixture.do(route.method, route.path, "", nil)
			if got, want := recorder.Code, http.StatusUnauthorized; got != want {
				test.Errorf("status: got %d, want %d", got, want)
			}
		})
	}
}

func TestSearchUsers(test *testing.T) {
	fixture := newFixture(test)
	currentUser := fixture.register("gabriel")
	fixture.register("gabriela")
	token := fixture.login("gabriel")

	recorder := fixture.do(http.MethodGet, "/api/users?search=gabri", token, nil)
	if got, want := recorder.Code, http.StatusOK; got != want {
		test.Fatalf("status: got %d, want %d (%s)", got, want, recorder.Body)
	}

	var results []userResult
	if failure := json.Unmarshal(recorder.Body.Bytes(), &results); failure != nil {
		test.Fatalf("decode results: %v", failure)
	}
	if got, want := len(results), 1; got != want {
		test.Fatalf("result count: got %d, want %d", got, want)
	}
	if results[0].ID == currentUser.ID {
		test.Error("search returned the caller")
	}
}

func TestCreateDirectConversationIsIdempotent(test *testing.T) {
	fixture := newFixture(test)
	fixture.register("alice")
	bob := fixture.register("bob")
	token := fixture.login("alice")

	body := createConversationRequest{Type: models.ConversationDirect, Members: []int64{bob.ID}}

	first := fixture.do(http.MethodPost, "/api/conversations", token, body)
	if got, want := first.Code, http.StatusCreated; got != want {
		test.Fatalf("first create: got %d, want %d (%s)", got, want, first.Body)
	}

	second := fixture.do(http.MethodPost, "/api/conversations", token, body)
	if got, want := second.Code, http.StatusOK; got != want {
		test.Fatalf("second create: got %d, want %d (%s)", got, want, second.Body)
	}

	var firstConversation, secondConversation models.Conversation
	_ = json.Unmarshal(first.Body.Bytes(), &firstConversation)
	_ = json.Unmarshal(second.Body.Bytes(), &secondConversation)

	if firstConversation.ID != secondConversation.ID {
		test.Errorf("duplicate conversations created: %d and %d", firstConversation.ID, secondConversation.ID)
	}
}

func TestCreateGroupConversation(test *testing.T) {
	fixture := newFixture(test)
	fixture.register("alice")
	bob := fixture.register("bob")
	token := fixture.login("alice")

	recorder := fixture.do(http.MethodPost, "/api/conversations", token, createConversationRequest{
		Type: models.ConversationGroup, Name: "team", Members: []int64{bob.ID},
	})
	if got, want := recorder.Code, http.StatusCreated; got != want {
		test.Fatalf("status: got %d, want %d (%s)", got, want, recorder.Body)
	}

	var conversation models.Conversation
	if failure := json.Unmarshal(recorder.Body.Bytes(), &conversation); failure != nil {
		test.Fatalf("decode conversation: %v", failure)
	}
	if got, want := len(conversation.Members), 2; got != want {
		test.Errorf("member count: got %d, want %d", got, want)
	}
	for _, member := range conversation.Members {
		if member.Username == "alice" && member.Role != models.RoleAdmin {
			test.Errorf("creator role: got %q, want %q", member.Role, models.RoleAdmin)
		}
	}
}

func TestCreateDirectConversationWithSelfIsRejected(test *testing.T) {
	fixture := newFixture(test)
	currentUser := fixture.register("gabriel")
	token := fixture.login("gabriel")

	recorder := fixture.do(http.MethodPost, "/api/conversations", token, createConversationRequest{
		Type: models.ConversationDirect, Members: []int64{currentUser.ID},
	})
	if got, want := recorder.Code, http.StatusBadRequest; got != want {
		test.Errorf("status: got %d, want %d (%s)", got, want, recorder.Body)
	}
}

// TestNonMemberCannotReadMessages é o teste central de autorização: quem
// está de fora não pode ler uma conversa da qual não participa, nem saber
// se ela existe.
func TestNonMemberCannotReadMessages(test *testing.T) {
	fixture := newFixture(test)
	fixture.register("alice")
	bob := fixture.register("bob")
	fixture.register("outsider")

	aliceToken := fixture.login("alice")
	outsiderToken := fixture.login("outsider")

	recorder := fixture.do(http.MethodPost, "/api/conversations", aliceToken, createConversationRequest{
		Type: models.ConversationDirect, Members: []int64{bob.ID},
	})
	var conversation models.Conversation
	_ = json.Unmarshal(recorder.Body.Bytes(), &conversation)

	recorder = fixture.do(http.MethodGet, "/api/conversations/"+itoa(conversation.ID)+"/messages", outsiderToken, nil)
	if got, want := recorder.Code, http.StatusNotFound; got != want {
		test.Errorf("outsider status: got %d, want %d (%s)", got, want, recorder.Body)
	}

	recorder = fixture.do(http.MethodGet, "/api/conversations/"+itoa(conversation.ID)+"/messages", aliceToken, nil)
	if got, want := recorder.Code, http.StatusOK; got != want {
		test.Errorf("member status: got %d, want %d (%s)", got, want, recorder.Body)
	}
}

func TestAddAndRemoveMembers(test *testing.T) {
	fixture := newFixture(test)
	fixture.register("alice")
	bob := fixture.register("bob")
	carol := fixture.register("carol")

	token := fixture.login("alice")

	recorder := fixture.do(http.MethodPost, "/api/conversations", token, createConversationRequest{
		Type: models.ConversationGroup, Name: "team", Members: []int64{bob.ID},
	})
	var conversation models.Conversation
	_ = json.Unmarshal(recorder.Body.Bytes(), &conversation)

	// Adiciona carol.
	recorder = fixture.do(http.MethodPost, "/api/conversations/"+itoa(conversation.ID)+"/members", token,
		addMembersRequest{Members: []int64{carol.ID}})
	if got, want := recorder.Code, http.StatusOK; got != want {
		test.Fatalf("add members: got %d, want %d (%s)", got, want, recorder.Body)
	}

	var updated models.Conversation
	_ = json.Unmarshal(recorder.Body.Bytes(), &updated)
	if got, want := len(updated.Members), 3; got != want {
		test.Errorf("member count after add: got %d, want %d", got, want)
	}

	// Remove bob.
	recorder = fixture.do(http.MethodDelete,
		"/api/conversations/"+itoa(conversation.ID)+"/members/"+itoa(bob.ID), token, nil)
	if got, want := recorder.Code, http.StatusOK; got != want {
		test.Fatalf("remove member: got %d, want %d (%s)", got, want, recorder.Body)
	}

	recorder = fixture.do(http.MethodGet, "/api/conversations", token, nil)
	var conversations []models.Conversation
	_ = json.Unmarshal(recorder.Body.Bytes(), &conversations)
	for _, conversation := range conversations {
		if conversation.ID != conversation.ID {
			continue
		}
		if got, want := len(conversation.Members), 2; got != want {
			test.Errorf("member count after remove: got %d, want %d", got, want)
		}
	}
}

// TestNonAdminCannotRemoveOthers cobre a checagem de papel.
func TestNonAdminCannotRemoveOthers(test *testing.T) {
	fixture := newFixture(test)
	fixture.register("alice")
	bob := fixture.register("bob")
	carol := fixture.register("carol")

	aliceToken := fixture.login("alice")
	bobToken := fixture.login("bob")

	recorder := fixture.do(http.MethodPost, "/api/conversations", aliceToken, createConversationRequest{
		Type: models.ConversationGroup, Name: "team", Members: []int64{bob.ID, carol.ID},
	})
	var conversation models.Conversation
	_ = json.Unmarshal(recorder.Body.Bytes(), &conversation)

	// Bob é um membro comum, então não pode remover carol.
	recorder = fixture.do(http.MethodDelete,
		"/api/conversations/"+itoa(conversation.ID)+"/members/"+itoa(carol.ID), bobToken, nil)
	if got, want := recorder.Code, http.StatusForbidden; got != want {
		test.Errorf("status: got %d, want %d (%s)", got, want, recorder.Body)
	}

	// Mas ele sempre pode remover a si mesmo.
	recorder = fixture.do(http.MethodDelete,
		"/api/conversations/"+itoa(conversation.ID)+"/members/"+itoa(bob.ID), bobToken, nil)
	if got, want := recorder.Code, http.StatusOK; got != want {
		test.Errorf("self-removal status: got %d, want %d (%s)", got, want, recorder.Body)
	}
}

func TestAddMembersToDirectConversationIsRejected(test *testing.T) {
	fixture := newFixture(test)
	fixture.register("alice")
	bob := fixture.register("bob")
	carol := fixture.register("carol")
	token := fixture.login("alice")

	recorder := fixture.do(http.MethodPost, "/api/conversations", token, createConversationRequest{
		Type: models.ConversationDirect, Members: []int64{bob.ID},
	})
	var conversation models.Conversation
	_ = json.Unmarshal(recorder.Body.Bytes(), &conversation)

	recorder = fixture.do(http.MethodPost, "/api/conversations/"+itoa(conversation.ID)+"/members", token,
		addMembersRequest{Members: []int64{carol.ID}})
	if got, want := recorder.Code, http.StatusBadRequest; got != want {
		test.Errorf("status: got %d, want %d (%s)", got, want, recorder.Body)
	}
}

func TestListMessagesPaginationBounds(test *testing.T) {
	fixture := newFixture(test)
	fixture.register("alice")
	bob := fixture.register("bob")
	token := fixture.login("alice")

	recorder := fixture.do(http.MethodPost, "/api/conversations", token, createConversationRequest{
		Type: models.ConversationDirect, Members: []int64{bob.ID},
	})
	var conversation models.Conversation
	_ = json.Unmarshal(recorder.Body.Bytes(), &conversation)

	// Um limite acima do máximo precisa ser reduzido ao máximo, não atendido.
	recorder = fixture.do(http.MethodGet,
		"/api/conversations/"+itoa(conversation.ID)+"/messages?limit=99999", token, nil)
	if got, want := recorder.Code, http.StatusOK; got != want {
		test.Errorf("status: got %d, want %d (%s)", got, want, recorder.Body)
	}

	// Parâmetros malformados são erro do cliente.
	for _, query := range []string{"?before=abc", "?limit=-1"} {
		recorder = fixture.do(http.MethodGet,
			"/api/conversations/"+itoa(conversation.ID)+"/messages"+query, token, nil)
		if got, want := recorder.Code, http.StatusBadRequest; got != want {
			test.Errorf("query %q status: got %d, want %d (%s)", query, got, want, recorder.Body)
		}
	}
}

func TestInvalidConversationIDIsRejected(test *testing.T) {
	fixture := newFixture(test)
	fixture.register("alice")
	token := fixture.login("alice")

	recorder := fixture.do(http.MethodGet, "/api/conversations/abc/messages", token, nil)
	if got, want := recorder.Code, http.StatusBadRequest; got != want {
		test.Errorf("status: got %d, want %d (%s)", got, want, recorder.Body)
	}
}

// TestWrongMethodIsRejected depende dos padrões de rota do Go 1.22, que
// devolvem 405 para um método que o mux não conhece.
func TestWrongMethodIsRejected(test *testing.T) {
	fixture := newFixture(test)

	recorder := fixture.do(http.MethodDelete, "/api/health", "", nil)
	if got, want := recorder.Code, http.StatusMethodNotAllowed; got != want {
		test.Errorf("status: got %d, want %d", got, want)
	}
}

// itoa formata um ID para uso num caminho de URL.
func itoa(value int64) string {
	return strconv.FormatInt(value, 10)
}

// TestRemoveMemberFromDirectConversationIsRejected mantém intacta uma
// conversa individual: sair dela permitiria criar uma segunda conversa
// para o mesmo par.
func TestRemoveMemberFromDirectConversationIsRejected(test *testing.T) {
	fixture := newFixture(test)
	alice := fixture.register("alice")
	bob := fixture.register("bob")
	token := fixture.login("alice")

	recorder := fixture.do(http.MethodPost, "/api/conversations", token, createConversationRequest{
		Type: models.ConversationDirect, Members: []int64{bob.ID},
	})
	var conversation models.Conversation
	_ = json.Unmarshal(recorder.Body.Bytes(), &conversation)

	recorder = fixture.do(http.MethodDelete,
		"/api/conversations/"+itoa(conversation.ID)+"/members/"+itoa(alice.ID), token, nil)
	if got, want := recorder.Code, http.StatusBadRequest; got != want {
		test.Fatalf("leave direct: got %d, want %d (%s)", got, want, recorder.Body)
	}

	// O par ainda aponta para a mesma conversa.
	recorder = fixture.do(http.MethodPost, "/api/conversations", token, createConversationRequest{
		Type: models.ConversationDirect, Members: []int64{bob.ID},
	})
	if got, want := recorder.Code, http.StatusOK; got != want {
		test.Errorf("recreate direct: got %d, want %d (existing conversation)", got, want)
	}
}
