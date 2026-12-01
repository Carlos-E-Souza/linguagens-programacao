package auth

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

// testHasher usa o custo de bcrypt mais barato: gerar hashes com o custo
// de produção deixaria a suíte lenta sem necessidade.
func testHasher() *Hasher {
	return NewHasher(bcrypt.MinCost)
}

func testIssuer(test *testing.T) *TokenIssuer {
	test.Helper()

	issuer, failure := NewTokenIssuer("test-secret-that-is-long-enough", time.Hour)
	if failure != nil {
		test.Fatalf("NewTokenIssuer() failed: %v", failure)
	}
	return issuer
}

func TestHashPasswordAndCheck(test *testing.T) {
	hasher := testHasher()

	hash, failure := hasher.HashPassword("correct horse battery")
	if failure != nil {
		test.Fatalf("HashPassword() failed: %v", failure)
	}

	if strings.Contains(hash, "correct horse battery") {
		test.Fatal("the hash contains the plaintext password")
	}
	if failure := hasher.CheckPassword(hash, "correct horse battery"); failure != nil {
		test.Errorf("CheckPassword(correct) failed: %v", failure)
	}
	if failure := hasher.CheckPassword(hash, "wrong password"); !errors.Is(failure, ErrInvalidCredentials) {
		test.Errorf("CheckPassword(wrong) error = %v, want ErrInvalidCredentials", failure)
	}
}

// TestHashPasswordIsSalted prova que duas senhas idênticas geram hashes
// diferentes, o que torna inútil uma rainbow table.
func TestHashPasswordIsSalted(test *testing.T) {
	hasher := testHasher()

	first, failure := hasher.HashPassword("same password")
	if failure != nil {
		test.Fatalf("HashPassword() failed: %v", failure)
	}
	second, failure := hasher.HashPassword("same password")
	if failure != nil {
		test.Fatalf("HashPassword() failed: %v", failure)
	}

	if first == second {
		test.Error("identical passwords produced identical hashes (no salt)")
	}
}

func TestHashPasswordRejectsShortPassword(test *testing.T) {
	hasher := testHasher()

	if _, failure := hasher.HashPassword("short"); !errors.Is(failure, ErrWeakPassword) {
		test.Errorf("short password error = %v, want ErrWeakPassword", failure)
	}
}

// TestHashPasswordRejectsOverlongPassword protege o limite de 72 bytes do
// bcrypt: além dele o final é ignorado sem aviso, e a senha guardada não
// seria a que o usuário digitou.
func TestHashPasswordRejectsOverlongPassword(test *testing.T) {
	hasher := testHasher()

	if _, failure := hasher.HashPassword(strings.Repeat("a", 73)); failure == nil {
		test.Error("expected an error for a password longer than 72 bytes")
	}
}

func TestTokenRoundTrip(test *testing.T) {
	issuer := testIssuer(test)

	token, failure := issuer.GenerateToken(42)
	if failure != nil {
		test.Fatalf("GenerateToken() failed: %v", failure)
	}

	userID, failure := issuer.ValidateToken(token)
	if failure != nil {
		test.Fatalf("ValidateToken() failed: %v", failure)
	}
	if got, want := userID, int64(42); got != want {
		test.Errorf("user id: got %d, want %d", got, want)
	}
}

func TestValidateTokenRejectsExpired(test *testing.T) {
	// Uma expiração negativa não pode ser configurada, então o token é
	// gerado diretamente com um horário no passado.
	issuer, failure := NewTokenIssuer("test-secret-that-is-long-enough", time.Hour)
	if failure != nil {
		test.Fatalf("NewTokenIssuer() failed: %v", failure)
	}

	claims := jwt.RegisteredClaims{
		Subject:   "1",
		IssuedAt:  jwt.NewNumericDate(time.Now().Add(-2 * time.Hour)),
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Hour)),
	}
	signed, failure := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte("test-secret-that-is-long-enough"))
	if failure != nil {
		test.Fatalf("sign token: %v", failure)
	}

	if _, failure := issuer.ValidateToken(signed); !errors.Is(failure, ErrInvalidToken) {
		test.Errorf("expired token error = %v, want ErrInvalidToken", failure)
	}
}

func TestValidateTokenRejectsWrongSecret(test *testing.T) {
	issuer := testIssuer(test)

	other, failure := NewTokenIssuer("a-completely-different-secret", time.Hour)
	if failure != nil {
		test.Fatalf("NewTokenIssuer() failed: %v", failure)
	}

	token, failure := other.GenerateToken(1)
	if failure != nil {
		test.Fatalf("GenerateToken() failed: %v", failure)
	}

	if _, failure := issuer.ValidateToken(token); !errors.Is(failure, ErrInvalidToken) {
		test.Errorf("foreign token error = %v, want ErrInvalidToken", failure)
	}
}

// TestValidateTokenRejectsAlgNone é o clássico ataque ao JWT: um token
// que declara "alg": "none" não tem assinatura nenhuma. Fixar o método é
// o que o faz falhar.
func TestValidateTokenRejectsAlgNone(test *testing.T) {
	issuer := testIssuer(test)

	claims := jwt.RegisteredClaims{
		Subject:   "1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodNone, claims)

	unsigned, failure := token.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if failure != nil {
		test.Fatalf("sign none token: %v", failure)
	}

	if _, failure := issuer.ValidateToken(unsigned); !errors.Is(failure, ErrInvalidToken) {
		test.Errorf("alg=none token error = %v, want ErrInvalidToken", failure)
	}
}

// TestValidateTokenRejectsGarbage cobre entrada malformada vinda de um cliente.
func TestValidateTokenRejectsGarbage(test *testing.T) {
	issuer := testIssuer(test)

	for _, rawText := range []string{"", "not-a-token", "a.b.c", "Bearer x"} {
		if _, failure := issuer.ValidateToken(rawText); !errors.Is(failure, ErrInvalidToken) {
			test.Errorf("ValidateToken(%q) error = %v, want ErrInvalidToken", rawText, failure)
		}
	}
}

// TestNewTokenIssuerRejectsEmptySecret protege a regra de falhar cedo do
// plano: um servidor sem segredo não pode subir.
func TestNewTokenIssuerRejectsEmptySecret(test *testing.T) {
	if _, failure := NewTokenIssuer("", time.Hour); failure == nil {
		test.Error("expected an error for an empty secret")
	}
}

func TestBearerToken(test *testing.T) {
	cases := []struct {
		name    string
		header  string
		want    string
		wantErr bool
	}{
		{"standard", "Bearer abc.def.ghi", "abc.def.ghi", false},
		{"lowercase scheme", "bearer abc.def.ghi", "abc.def.ghi", false},
		{"mixed case scheme", "BeArEr abc.def.ghi", "abc.def.ghi", false},
		{"empty header", "", "", true},
		{"scheme only", "Bearer ", "", true},
		{"wrong scheme", "Basic abc.def.ghi", "", true},
		{"no scheme", "abc.def.ghi", "", true},
	}

	for _, testCase := range cases {
		test.Run(testCase.name, func(test *testing.T) {
			got, failure := BearerToken(testCase.header)
			if (failure != nil) != testCase.wantErr {
				test.Fatalf("BearerToken() error = %v, wantErr = %v", failure, testCase.wantErr)
			}
			if got != testCase.want {
				test.Errorf("token: got %q, want %q", got, testCase.want)
			}
		})
	}
}
