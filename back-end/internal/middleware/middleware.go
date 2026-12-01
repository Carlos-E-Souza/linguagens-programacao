package middleware

import (
	"bufio"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/httputil"
)

// statusRecorder envolve http.ResponseWriter para lembrar o código de
// status.
//
// http.ResponseWriter não expõe o status recebido, então um middleware de
// log não consegue saber se uma requisição terminou em 200 ou 500 sem
// interceptar o próprio WriteHeader. Embutir a interface faz todos os
// outros métodos serem repassados sem mudança.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

// WriteHeader registra o status e o repassa ao writer real.
func (recorder *statusRecorder) WriteHeader(status int) {
	recorder.status = status
	recorder.ResponseWriter.WriteHeader(status)
}

// Write cobre handlers que nunca chamam WriteHeader explicitamente: nesse
// caso o Go assume 200 na primeira escrita.
func (recorder *statusRecorder) Write(encoded []byte) (int, error) {
	if recorder.status == 0 {
		recorder.status = http.StatusOK
	}
	return recorder.ResponseWriter.Write(encoded)
}

// Hijack repassa a tomada da conexão de que um upgrade WebSocket precisa.
//
// Embutir http.ResponseWriter não basta sozinho: o valor embutido é a
// *interface*, que não anuncia Hijack, então websocket.Accept não
// encontraria um http.Hijacker e falharia com 501. Repassar
// explicitamente mantém o upgrade funcionando e ainda registra o status
// das requisições comuns.
func (recorder *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, found := recorder.ResponseWriter.(http.Hijacker)
	if !found {
		return nil, nil, http.ErrNotSupported
	}
	return hijacker.Hijack()
}

// Flush repassa os flushes de streaming, pelo mesmo motivo de Hijack.
func (recorder *statusRecorder) Flush() {
	if flusher, found := recorder.ResponseWriter.(http.Flusher); found {
		flusher.Flush()
	}
}

// Logging registra uma linha por requisição com método, caminho, status e
// duração. A duração é a primeira coisa a olhar quando algo parece lento,
// então é medida aqui em vez de ficar no palpite.
func Logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		start := time.Now()
		recorder := &statusRecorder{ResponseWriter: writer}

		next.ServeHTTP(recorder, request)

		// Um handler que não escreveu nada ainda assim terminou com 200.
		if recorder.status == 0 {
			recorder.status = http.StatusOK
		}

		slog.Info("http request",
			"method", request.Method,
			"path", request.URL.Path,
			"status", recorder.status,
			"duration", time.Since(start),
		)
	})
}

// Recover transforma um panic num handler numa resposta 500 em vez de uma
// conexão derrubada e um processo encerrado.
//
// A recuperação precisa acontecer numa função adiada (defer): recover()
// só interrompe um panic quando chamado diretamente de uma chamada adiada
// na goroutine que entrou em panic. Um panic em outra goroutine não pode
// ser capturado aqui, e por isso o hub e os workers de persistência fazem
// a própria recuperação.
func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error("panic recovered",
					"error", recovered,
					"method", request.Method,
					"path", request.URL.Path,
				)
				httputil.WriteError(writer, http.StatusInternalServerError,
					"internal_error", "internal server error")
			}
		}()

		next.ServeHTTP(writer, request)
	})
}
