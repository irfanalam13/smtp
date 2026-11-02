package controlplane

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSMTPProviderProbeVerifiesConnectionWithoutSendingMessage(t *testing.T) {
	host, port, commands := startSMTPProbeServer(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err := probeSMTPProvider(ctx, smtpProbeConfiguration{
		host:    host,
		port:    port,
		tlsMode: "none",
	}, nil)
	if err != nil {
		t.Fatalf("probe SMTP server: %v", err)
	}

	got := <-commands
	if !strings.HasPrefix(got, "EHLO ") {
		t.Fatalf("first command=%q, want EHLO", got)
	}
	if got := <-commands; got != "NOOP" {
		t.Fatalf("second command=%q, want NOOP", got)
	}
	select {
	case command := <-commands:
		if strings.HasPrefix(command, "MAIL ") || strings.HasPrefix(command, "RCPT ") || command == "DATA" {
			t.Fatalf("provider test attempted to send a message with %q", command)
		}
	default:
	}
}

func TestSMTPProviderProbeRequiresSTARTTLSAndDoesNotDowngrade(t *testing.T) {
	host, port, commands := startSMTPProbeServer(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err := probeSMTPProvider(ctx, smtpProbeConfiguration{
		host:     host,
		port:     port,
		username: "private-login",
		password: "private-password",
		tlsMode:  "starttls_required",
	}, nil)
	if err == nil || smtpProbeFailureCategory(err) != "tls_failed" {
		t.Fatalf("probe error=%v, category=%q; want required TLS failure", err, smtpProbeFailureCategory(err))
	}
	if got := <-commands; !strings.HasPrefix(got, "EHLO ") {
		t.Fatalf("first command=%q, want EHLO", got)
	}
	select {
	case command := <-commands:
		if strings.HasPrefix(command, "AUTH ") || strings.HasPrefix(command, "MAIL ") {
			t.Fatalf("probe sent a command before required TLS: %q", command)
		}
	case <-time.After(100 * time.Millisecond):
	}
}

func TestSMTPProviderProbeAuthenticatesOnlyAfterVerifiedSTARTTLS(t *testing.T) {
	host, port, roots, authenticated := startSMTPProbeTLSServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	err := probeSMTPProvider(ctx, smtpProbeConfiguration{
		host:     host,
		port:     port,
		username: "probe-user",
		password: "probe-password",
		tlsMode:  "starttls_required",
	}, roots)
	if err != nil {
		t.Fatalf("probe trusted SMTP TLS server: %v", err)
	}
	select {
	case valid := <-authenticated:
		if !valid {
			t.Fatal("SMTP server did not receive configured credentials after TLS")
		}
	case <-time.After(time.Second):
		t.Fatal("SMTP server did not observe authentication")
	}
}

func TestSMTPProviderProbeRejectsMissingConfigurationAndRequiresWriteScope(t *testing.T) {
	t.Setenv("APP_ENVIRONMENT", "development")
	t.Setenv("SMTP_DELIVERY_ENABLED", "false")
	t.Setenv("SMTP_RELAY_HOST", "")
	t.Setenv("SMTP_RELAY_PORT", "")
	t.Setenv("SMTP_RELAY_USERNAME", "")
	t.Setenv("SMTP_RELAY_PASSWORD", "")
	t.Setenv("SMTP_RELAY_FROM", "")
	t.Setenv("SMTP_RELAY_TLS_MODE", "")

	store := NewStore()
	handler := Handler{Store: store, DevMode: true}.Routes()
	request := httptest.NewRequest(http.MethodPost, "/v1/sending/provider/test", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated provider test returned %d: %s", response.Code, response.Body)
	}

	principal := store.Principal("provider-probe-read-only")
	_, key, err := store.CreateKey(principal, "provider-probe-read-only", []string{"delivery:read"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodPost, "/v1/sending/provider/test", nil)
	request.Header.Set("Authorization", "Bearer "+key)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("read-only provider test returned %d: %s", response.Code, response.Body)
	}

	request = httptest.NewRequest(http.MethodPost, "/v1/sending/provider/test", nil)
	request.Header.Set("X-Dev-Subject", "provider-probe-owner")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable ||
		!strings.Contains(response.Body.String(), "SMTP_PROVIDER_NOT_CONFIGURED") {
		t.Fatalf("unconfigured provider test returned %d: %s", response.Code, response.Body)
	}
}

func startSMTPProbeServer(t *testing.T, advertiseStartTLS bool) (string, int, <-chan string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	commands := make(chan string, 8)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()

		reader := bufio.NewReader(connection)
		writer := bufio.NewWriter(connection)
		if _, writeErr := fmt.Fprint(writer, "220 localhost ESMTP\r\n"); writeErr != nil {
			return
		}
		if writer.Flush() != nil {
			return
		}
		for {
			line, readErr := reader.ReadString('\n')
			if readErr != nil {
				return
			}
			command := strings.TrimSpace(line)
			commands <- command
			switch {
			case strings.HasPrefix(command, "EHLO "):
				if advertiseStartTLS {
					_, _ = fmt.Fprint(writer, "250-localhost\r\n250-STARTTLS\r\n250 HELP\r\n")
				} else {
					_, _ = fmt.Fprint(writer, "250-localhost\r\n250 HELP\r\n")
				}
			case command == "NOOP":
				_, _ = fmt.Fprint(writer, "250 OK\r\n")
			case command == "QUIT":
				_, _ = fmt.Fprint(writer, "221 Bye\r\n")
				_ = writer.Flush()
				return
			default:
				_, _ = fmt.Fprint(writer, "500 unexpected command\r\n")
			}
			if writer.Flush() != nil {
				return
			}
		}
	}()

	host, rawPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil {
		t.Fatal(err)
	}
	return host, port, commands
}

func startSMTPProbeTLSServer(t *testing.T) (string, int, *x509.CertPool, <-chan bool) {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	certificateDER, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	privateKeyDER, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificateDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKeyDER}),
	)
	if err != nil {
		t.Fatal(err)
	}
	root, err := x509.ParseCertificate(certificateDER)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	authenticated := make(chan bool, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()

		reader := bufio.NewReader(connection)
		writer := bufio.NewWriter(connection)
		if _, writeErr := fmt.Fprint(writer, "220 localhost ESMTP\r\n"); writeErr != nil || writer.Flush() != nil {
			return
		}
		if _, readErr := reader.ReadString('\n'); readErr != nil {
			return
		}
		if _, writeErr := fmt.Fprint(writer, "250-localhost\r\n250-STARTTLS\r\n250 HELP\r\n"); writeErr != nil || writer.Flush() != nil {
			return
		}
		startTLS, readErr := reader.ReadString('\n')
		if readErr != nil || strings.TrimSpace(startTLS) != "STARTTLS" {
			authenticated <- false
			return
		}
		if _, writeErr := fmt.Fprint(writer, "220 Begin TLS\r\n"); writeErr != nil || writer.Flush() != nil {
			return
		}

		secureConnection := tls.Server(connection, &tls.Config{
			Certificates: []tls.Certificate{certificate},
			MinVersion:   tls.VersionTLS12,
		})
		if secureConnection.Handshake() != nil {
			authenticated <- false
			return
		}
		reader = bufio.NewReader(secureConnection)
		writer = bufio.NewWriter(secureConnection)
		if _, readErr := reader.ReadString('\n'); readErr != nil {
			return
		}
		if _, writeErr := fmt.Fprint(writer, "250-localhost\r\n250-AUTH PLAIN\r\n250 HELP\r\n"); writeErr != nil || writer.Flush() != nil {
			return
		}
		authLine, readErr := reader.ReadString('\n')
		if readErr != nil {
			authenticated <- false
			return
		}
		parts := strings.Fields(authLine)
		valid := len(parts) == 3 && strings.EqualFold(parts[0], "AUTH") && strings.EqualFold(parts[1], "PLAIN")
		if valid {
			decoded, decodeErr := base64.StdEncoding.DecodeString(parts[2])
			valid = decodeErr == nil && string(decoded) == "\x00probe-user\x00probe-password"
		}
		if valid {
			_, _ = fmt.Fprint(writer, "235 2.7.0 Authentication successful\r\n")
		} else {
			_, _ = fmt.Fprint(writer, "535 5.7.8 Authentication credentials invalid\r\n")
		}
		if writer.Flush() != nil {
			authenticated <- false
			return
		}
		noop, readErr := reader.ReadString('\n')
		if readErr != nil || strings.TrimSpace(noop) != "NOOP" {
			authenticated <- false
			return
		}
		_, _ = fmt.Fprint(writer, "250 OK\r\n")
		if writer.Flush() != nil {
			authenticated <- false
			return
		}
		quit, readErr := reader.ReadString('\n')
		if readErr != nil || strings.TrimSpace(quit) != "QUIT" {
			authenticated <- false
			return
		}
		_, _ = fmt.Fprint(writer, "221 Bye\r\n")
		_ = writer.Flush()
		authenticated <- valid
	}()

	_, rawPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil {
		t.Fatal(err)
	}
	return "localhost", port, roots, authenticated
}
