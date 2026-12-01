package config

import (
	"testing"
	"time"
)

// TestLoadDefaults confere que todo campo cai no padrão documentado
// quando o ambiente está completamente vazio.
// t.Setenv define temporariamente uma variável de ambiente e restaura o
// valor anterior automaticamente ao fim do teste; ele também marca o
// teste como não paralelizável, o que não é problema aqui porque só uma
// goroutine mexe no ambiente por vez.
func TestLoadDefaults(test *testing.T) {
	// Aponta o carregador para um ambiente vazio e controlado.
	test.Setenv("SERVER_ADDRESS", "")
	test.Setenv("DATABASE_PATH", "")
	test.Setenv("JWT_SECRET", "")
	test.Setenv("PERSISTENCE_WORKERS", "")
	test.Setenv("DEV_MODE", "true") // tolera o segredo vazio neste teste

	configuration, failure := Load()
	if failure != nil {
		test.Fatalf("Load() returned unexpected error: %v", failure)
	}

	// Pares got/want: o relatório de divergência idiomático, para a linha
	// de falha mostrar os dois valores de uma vez.
	if got, want := configuration.ServerAddress, ":8080"; got != want {
		test.Errorf("ServerAddress: got %q, want %q", got, want)
	}
	if got, want := configuration.DatabasePath, "./chat.db"; got != want {
		test.Errorf("DatabasePath: got %q, want %q", got, want)
	}
	if got, want := configuration.PersistenceWorkers, 4; got != want {
		test.Errorf("PersistenceWorkers: got %d, want %d", got, want)
	}
	if got, want := configuration.PingInterval, 30*time.Second; got != want {
		test.Errorf("PingInterval: got %v, want %v", got, want)
	}
	if got, want := configuration.PongTimeout, 60*time.Second; got != want {
		test.Errorf("PongTimeout: got %v, want %v", got, want)
	}
	if got, want := configuration.TokenExpiry, 24*time.Hour; got != want {
		test.Errorf("TokenExpiry: got %v, want %v", got, want)
	}
	if got, want := configuration.ClientQueueSize, 256; got != want {
		test.Errorf("ClientQueueSize: got %d, want %d", got, want)
	}
	if got, want := configuration.PersistenceQueueSize, 4096; got != want {
		test.Errorf("PersistenceQueueSize: got %d, want %d", got, want)
	}
}

// TestLoadDevModeSuppliesSecret cobre a lacuna entre "DEV_MODE tolera um
// segredo ausente" e "o emissor de tokens recusa um segredo vazio": sem
// uma chave provisória o servidor subiria e depois falharia.
func TestLoadDevModeSuppliesSecret(test *testing.T) {
	test.Setenv("JWT_SECRET", "")
	test.Setenv("DEV_MODE", "true")

	configuration, failure := Load()
	if failure != nil {
		test.Fatalf("Load() in dev mode returned an error: %v", failure)
	}
	if configuration.JWTSecret == "" {
		test.Error("dev mode must supply a non-empty placeholder secret")
	}
}

// TestPprofRequiresDevMode protege os endpoints do profiler: eles expõem
// detalhes internos e não têm autenticação, então ativá-los numa
// configuração de produção precisa ser recusado em vez de obedecido em
// silêncio.
func TestPprofRequiresDevMode(test *testing.T) {
	test.Setenv("JWT_SECRET", "test-secret")
	test.Setenv("DEV_MODE", "false")
	test.Setenv("PPROF_ADDRESS", ":6060")

	if _, failure := Load(); failure == nil {
		test.Error("expected an error when PPROF_ADDRESS is set outside dev mode")
	}
}

// TestPprofAllowedInDevMode cobre o caminho de desenvolvimento.
func TestPprofAllowedInDevMode(test *testing.T) {
	test.Setenv("JWT_SECRET", "")
	test.Setenv("DEV_MODE", "true")
	test.Setenv("PPROF_ADDRESS", "127.0.0.1:6060")

	configuration, failure := Load()
	if failure != nil {
		test.Fatalf("Load() failed: %v", failure)
	}
	if got, want := configuration.PprofAddress, "127.0.0.1:6060"; got != want {
		test.Errorf("PprofAddress: got %q, want %q", got, want)
	}
	if !configuration.DevMode {
		test.Error("DevMode should be reported as true")
	}
}

// TestPprofDisabledByDefault documenta que um endereço não definido
// significa que nenhum servidor de depuração é iniciado.
func TestPprofDisabledByDefault(test *testing.T) {
	test.Setenv("JWT_SECRET", "test-secret")
	test.Setenv("DEV_MODE", "false")
	test.Setenv("PPROF_ADDRESS", "")

	configuration, failure := Load()
	if failure != nil {
		test.Fatalf("Load() failed: %v", failure)
	}
	if configuration.PprofAddress != "" {
		test.Errorf("PprofAddress should be empty by default, got %q", configuration.PprofAddress)
	}
}

// TestLoadRejectsEmptySecretOutsideDevMode protege a regra de falhar cedo:
// sem DEV_MODE, um JWT_SECRET vazio precisa impedir o servidor de subir
// com uma configuração inutilizável.
func TestLoadRejectsEmptySecretOutsideDevMode(test *testing.T) {
	test.Setenv("JWT_SECRET", "")
	test.Setenv("DEV_MODE", "false")

	_, failure := Load()
	if failure == nil {
		test.Fatal("Load() with empty JWT_SECRET and DEV_MODE=false must return an error")
	}
}

// TestLoadInvalidIntervals exercita o ramo de validação de ping/pong com
// uma tabela de combinações inválidas. O teste orientado a tabela mantém
// os casos como dados: acrescentar um é uma linha, e não mais uma cópia
// do corpo do teste.
func TestLoadInvalidIntervals(test *testing.T) {
	cases := []struct {
		name         string
		pingInterval string
		pongTimeout  string
		expectError  bool
	}{
		{"zero ping", "0s", "60s", true},
		{"pong before ping", "30s", "20s", true},
		{"unparseable ping", "not-a-duration", "60s", true},
		{"valid pair", "10s", "20s", false},
	}

	for _, testCase := range cases {
		test.Run(testCase.name, func(test *testing.T) {
			test.Setenv("PING_INTERVAL", testCase.pingInterval)
			test.Setenv("PONG_TIMEOUT", testCase.pongTimeout)
			test.Setenv("JWT_SECRET", "test-secret") // evita o caminho do modo dev
			test.Setenv("DEV_MODE", "false")

			_, failure := Load()
			if (failure != nil) != testCase.expectError {
				test.Errorf("Load() error = %v, want error: %v", failure, testCase.expectError)
			}
		})
	}
}
