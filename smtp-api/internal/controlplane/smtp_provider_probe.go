package controlplane

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"time"
)

const smtpProviderProbeTimeout = 8 * time.Second

type smtpProbeConfiguration struct {
	host     string
	port     int
	username string
	password string
	tlsMode  string
}

type smtpProviderTestResponse struct {
	Connected     bool      `json:"connected"`
	DeliveryMode  string    `json:"delivery_mode"`
	TLSMode       string    `json:"relay_tls_mode"`
	CheckedAt     time.Time `json:"checked_at"`
	DurationMS    int64     `json:"duration_ms"`
	ErrorCategory string    `json:"error_category,omitempty"`
	Message       string    `json:"message"`
}

type smtpProbeFailure struct {
	category string
	err      error
}

func (failure *smtpProbeFailure) Error() string {
	return failure.err.Error()
}

func (failure *smtpProbeFailure) Unwrap() error {
	return failure.err
}

func (h Handler) testSMTPProvider(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.principal(w, r, "delivery:write")
	if !ok {
		return
	}
	if !h.allow(r.Context(), "smtp-provider-test:"+principal.TenantID, 10, time.Minute) {
		w.Header().Set("Retry-After", "60")
		Error(w, http.StatusTooManyRequests, "rate_limited", "SMTP provider tests are temporarily rate limited")
		return
	}

	mode := submissionDeliveryMode()
	if !smtpRelayReady() || (mode != "mailpit" && mode != "relay") {
		Error(w, http.StatusServiceUnavailable, "smtp_provider_not_configured", "a valid server-side SMTP relay is required for a provider connection test")
		return
	}

	port, err := strconv.Atoi(strings.TrimSpace(os.Getenv("SMTP_RELAY_PORT")))
	if err != nil {
		Error(w, http.StatusServiceUnavailable, "smtp_provider_not_configured", "the configured SMTP relay port is invalid")
		return
	}
	tlsMode := relayTLSMode()
	if mode == "mailpit" && tlsMode == "" {
		tlsMode = "none"
	}
	configuration := smtpProbeConfiguration{
		host:     strings.TrimSpace(os.Getenv("SMTP_RELAY_HOST")),
		port:     port,
		username: os.Getenv("SMTP_RELAY_USERNAME"),
		password: os.Getenv("SMTP_RELAY_PASSWORD"),
		tlsMode:  tlsMode,
	}

	started := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), smtpProviderProbeTimeout)
	defer cancel()
	probeErr := probeSMTPProvider(ctx, configuration, nil)

	result := smtpProviderTestResponse{
		Connected:    probeErr == nil,
		DeliveryMode: mode,
		TLSMode:      configuration.tlsMode,
		CheckedAt:    time.Now().UTC(),
		DurationMS:   time.Since(started).Milliseconds(),
	}
	if probeErr != nil {
		category := smtpProbeFailureCategory(probeErr)
		slog.Warn("SMTP provider connection test failed",
			"request_id", w.Header().Get(requestIDHeader),
			"delivery_mode", mode,
			"error_category", category,
		)
		result.ErrorCategory = category
		result.Message = smtpProbeFailureMessage(category)
	} else {
		result.Message = "SMTP connection and configured authentication succeeded; no email was sent."
	}
	JSON(w, http.StatusOK, result)
}

func probeSMTPProvider(ctx context.Context, configuration smtpProbeConfiguration, roots *x509.CertPool) error {
	address := net.JoinHostPort(configuration.host, strconv.Itoa(configuration.port))
	dialer := net.Dialer{Timeout: 5 * time.Second}
	connection, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		if ctx.Err() != nil {
			return newSMTPProbeFailure("timeout", ctx.Err())
		}
		return newSMTPProbeFailure("connection_failed", err)
	}
	defer connection.Close()

	if deadline, ok := ctx.Deadline(); ok {
		if err := connection.SetDeadline(deadline); err != nil {
			return newSMTPProbeFailure("connection_failed", err)
		}
	}
	stopCancellation := context.AfterFunc(ctx, func() {
		_ = connection.SetDeadline(time.Now())
	})
	defer stopCancellation()

	tlsConfiguration := &tls.Config{
		ServerName: configuration.host,
		MinVersion: tls.VersionTLS12,
		RootCAs:    roots,
	}
	if configuration.tlsMode == "implicit_tls" {
		secureConnection := tls.Client(connection, tlsConfiguration)
		if err := secureConnection.HandshakeContext(ctx); err != nil {
			return newSMTPProbeFailure("tls_failed", err)
		}
		connection = secureConnection
	} else if configuration.tlsMode != "starttls_required" && configuration.tlsMode != "none" {
		return newSMTPProbeFailure("smtp_protocol_error", errors.New("unsupported SMTP TLS mode"))
	}

	client, err := smtp.NewClient(connection, configuration.host)
	if err != nil {
		if ctx.Err() != nil {
			return newSMTPProbeFailure("timeout", ctx.Err())
		}
		return newSMTPProbeFailure("smtp_protocol_error", err)
	}
	defer client.Close()

	if configuration.tlsMode == "starttls_required" {
		if supported, _ := client.Extension("STARTTLS"); !supported {
			return newSMTPProbeFailure("tls_failed", errors.New("SMTP server does not advertise STARTTLS"))
		}
		if err := client.StartTLS(tlsConfiguration); err != nil {
			if ctx.Err() != nil {
				return newSMTPProbeFailure("timeout", ctx.Err())
			}
			return newSMTPProbeFailure("tls_failed", err)
		}
	}

	if configuration.username != "" || configuration.password != "" {
		if supported, _ := client.Extension("AUTH"); !supported {
			return newSMTPProbeFailure("authentication_failed", errors.New("SMTP server does not advertise AUTH"))
		}
		authentication := smtp.PlainAuth("", configuration.username, configuration.password, configuration.host)
		if err := client.Auth(authentication); err != nil {
			if ctx.Err() != nil {
				return newSMTPProbeFailure("timeout", ctx.Err())
			}
			return newSMTPProbeFailure("authentication_failed", err)
		}
	}
	if err := client.Noop(); err != nil {
		if ctx.Err() != nil {
			return newSMTPProbeFailure("timeout", ctx.Err())
		}
		return newSMTPProbeFailure("smtp_protocol_error", err)
	}
	if err := client.Quit(); err != nil {
		if ctx.Err() != nil {
			return newSMTPProbeFailure("timeout", ctx.Err())
		}
		return newSMTPProbeFailure("smtp_protocol_error", err)
	}
	return nil
}

func newSMTPProbeFailure(category string, err error) error {
	return &smtpProbeFailure{category: category, err: err}
}

func smtpProbeFailureCategory(err error) string {
	var failure *smtpProbeFailure
	if errors.As(err, &failure) {
		return failure.category
	}
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return "timeout"
	}
	return "smtp_protocol_error"
}

func smtpProbeFailureMessage(category string) string {
	switch category {
	case "connection_failed":
		return "The configured SMTP server could not be reached."
	case "tls_failed":
		return "Secure SMTP negotiation failed; TLS was not downgraded."
	case "authentication_failed":
		return "The configured SMTP authentication was rejected."
	case "timeout":
		return "The SMTP provider connection test timed out."
	default:
		return "The SMTP server did not complete the connection test."
	}
}
