package middleware

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestLoggingPassesThroughAndRecordsStatus confere que o middleware não
// muda a resposta: ele só a observa.
func TestLoggingPassesThroughAndRecordsStatus(test *testing.T) {
	handler := Logging(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusTeapot)
		_, _ = writer.Write([]byte("short and stout"))
	}))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/health", nil))

	if got, want := recorder.Code, http.StatusTeapot; got != want {
		test.Errorf("status: got %d, want %d", got, want)
	}
	if got, want := recorder.Body.String(), "short and stout"; got != want {
		test.Errorf("body: got %q, want %q", got, want)
	}
}

// TestLoggingDefaultsToOK cobre um handler que escreve sem chamar
// WriteHeader, o que faz o Go assumir 200.
func TestLoggingDefaultsToOK(test *testing.T) {
	handler := Logging(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte("ok"))
	}))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil))

	if got, want := recorder.Code, http.StatusOK; got != want {
		test.Errorf("status: got %d, want %d", got, want)
	}
}

// TestRecoverConvertsPanicTo500 é o caso importante: um handler em panic
// não pode derrubar o processo.
func TestRecoverConvertsPanicTo500(test *testing.T) {
	// Silencia o log de panic esperado para a saída do teste ficar legível.
	slog.SetLogLoggerLevel(slog.LevelError + 100)
	test.Cleanup(func() { slog.SetLogLoggerLevel(slog.LevelInfo) })

	handler := Recover(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		panic("boom")
	}))

	recorder := httptest.NewRecorder()

	// Se Recover não funcionasse, esta chamada entraria em panic e
	// derrubaria o teste.
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil))

	if got, want := recorder.Code, http.StatusInternalServerError; got != want {
		test.Errorf("status: got %d, want %d", got, want)
	}
}

// TestRecoverLeavesNormalRequestsAlone protege contra o caminho de
// recuperação disparar quando nada deu errado.
func TestRecoverLeavesNormalRequestsAlone(test *testing.T) {
	handler := Recover(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusNoContent)
	}))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil))

	if got, want := recorder.Code, http.StatusNoContent; got != want {
		test.Errorf("status: got %d, want %d", got, want)
	}
}
