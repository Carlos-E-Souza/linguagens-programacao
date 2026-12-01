package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/auth"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/config"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/db"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/httputil"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/hub"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/middleware"
	storepkg "github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/store"
)

// shutdownTimeout limita quanto tempo esperamos pelas requisições em
// andamento antes de desistir e encerrar o processo mesmo assim.
const shutdownTimeout = 15 * time.Second

func main() {
	if failure := run(); failure != nil {
		slog.Error("server stopped with error", "error", failure)
		os.Exit(1)
	}
}

// run contém a lógica real para que todo caminho de falha possa devolver
// um erro em vez de chamar os.Exit, que pularia a limpeza adiada (defer).
func run() error {
	configuration, failure := config.Load()
	if failure != nil {
		return failure
	}

	// Logs em JSON por padrão: uma linha por evento, fácil de filtrar com
	// grep e de enviar a um coletor de logs.
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))

	signalContext, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	handle, failure := db.Open(signalContext, configuration.DatabasePath)
	if failure != nil {
		return failure
	}
	defer handle.Close()

	if failure := db.Migrate(signalContext, handle); failure != nil {
		return failure
	}

	store := db.NewStore(handle)

	issuer, failure := auth.NewTokenIssuer(configuration.JWTSecret, configuration.TokenExpiry)
	if failure != nil {
		return failure
	}

	// O pool de persistência e o hub sobem antes do servidor HTTP para que
	// uma requisição que chegue de imediato já encontre os dois prontos.
	//
	// O pool não fica preso a signalContext de propósito: signalContext é cancelado pelo sinal,
	// enquanto o hub ainda pode aceitar mensagens até ser parado mais
	// abaixo. O pool só para por pool.Shutdown, que o drena.
	pool := storepkg.NewPool(store, storepkg.DefaultOptions(configuration.PersistenceQueueSize, configuration.PersistenceWorkers))

	realtime := hub.New(configuration, store, pool)

	hubContext, stopHub := context.WithCancel(context.Background())
	defer stopHub()

	var background sync.WaitGroup
	background.Add(1)
	go func() {
		defer background.Done()
		realtime.Run(hubContext)
	}()

	apiServer := httputil.NewServer(configuration, store, auth.DefaultHasher(), issuer)
	apiServer.SetHub(realtime)

	// A ordem importa: Recover fica por fora para capturar também um panic
	// disparado dentro do próprio Logging.
	handler := middleware.Recover(middleware.Logging(apiServer.Routes()))

	// O profiler roda em endereço próprio para que a porta pública nunca o
	// exponha. config.Load já recusa PPROF_ADDRESS fora do modo dev, por
	// isso nenhuma proteção extra é necessária aqui.
	debugServer, failure := startDebugServer(configuration)
	if failure != nil {
		return failure
	}

	server := &http.Server{
		Addr:              configuration.ServerAddress,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errorChannel := make(chan error, 1)
	go func() {
		slog.Info("server listening", "address", configuration.ServerAddress)
		if failure := server.ListenAndServe(); failure != nil && !errors.Is(failure, http.ErrServerClosed) {
			errorChannel <- failure
			return
		}
		errorChannel <- nil
	}()

	select {
	case failure := <-errorChannel:
		return failure

	case <-signalContext.Done():
		slog.Info("shutdown signal received, draining connections")
	}

	// Para de aceitar novas requisições e espera as que estão em andamento.
	// O contexto é novo de propósito: signalContext já está cancelado neste ponto,
	// então reutilizá-lo abortaria a drenagem na hora.
	shutdownContext, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	if failure := server.Shutdown(shutdownContext); failure != nil {
		return failure
	}

	if debugServer != nil {
		if failure := debugServer.Shutdown(shutdownContext); failure != nil {
			slog.Warn("debug server did not stop cleanly", "error", failure)
		}
	}

	// A ordem importa. O hub para primeiro para que nenhuma mensagem nova
	// seja aceita, depois o pool drena tudo o que já foi aceito, e só então
	// o banco é fechado por baixo dele.
	stopHub()
	background.Wait()

	if failure := pool.Shutdown(shutdownContext); failure != nil {
		return failure
	}

	slog.Info("server stopped cleanly")
	return nil
}

// startDebugServer serve net/http/pprof em endereço próprio quando
// PPROF_ADDRESS está definido, e devolve nil quando não está.
//
// Os endpoints são registrados num mux dedicado em vez do principal para
// que uma instalação pública não os alcance nem adivinhando o caminho, e
// para que o profiler fique acessível sem autenticação enquanto a API
// continua protegida.
func startDebugServer(configuration config.Config) (*http.Server, error) {
	if configuration.PprofAddress == "" {
		return nil, nil
	}

	router := http.NewServeMux()
	router.HandleFunc("/debug/pprof/", pprof.Index)
	router.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	router.HandleFunc("/debug/pprof/profile", pprof.Profile)
	router.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	router.HandleFunc("/debug/pprof/trace", pprof.Trace)

	debugServer := &http.Server{
		Addr:              configuration.PprofAddress,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		slog.Warn("pprof debug server listening (development only)", "address", configuration.PprofAddress)
		if failure := debugServer.ListenAndServe(); failure != nil && !errors.Is(failure, http.ErrServerClosed) {
			slog.Error("pprof server stopped", "error", failure)
		}
	}()

	return debugServer, nil
}
