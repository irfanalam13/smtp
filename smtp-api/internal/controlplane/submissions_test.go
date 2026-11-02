package controlplane

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type fixedVerificationTXTResolver struct {
	name  string
	value string
}

func (resolver fixedVerificationTXTResolver) LookupTXT(name string) ([]string, error) {
	if name != resolver.name {
		return nil, fmt.Errorf("unexpected TXT lookup name %q", name)
	}
	return []string{resolver.value}, nil
}

type fixedStoreTXTResolver struct {
	name   string
	values []string
}

func (resolver fixedStoreTXTResolver) LookupTXT(name string) ([]string, error) {
	if name != resolver.name {
		return nil, fmt.Errorf("unexpected TXT lookup name %q", name)
	}
	return resolver.values, nil
}

func TestNormalizeSubmissionAndBuildMessage(t *testing.T) {
	submission, err := normalizeSubmission(submissionRequest{
		From:    "sender@example.test",
		To:      []string{"person@example.test", "other@example.test"},
		Subject: "Hello, 世界",
		Text:    "first line\nsecond line",
	})
	if err != nil {
		t.Fatal(err)
	}
	if submission.Text != "first line\r\nsecond line" {
		t.Fatalf("newlines were not normalized: %q", submission.Text)
	}
	message, err := submissionMessage(
		submission,
		"00000000-0000-0000-0000-000000000001",
		time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(message, []byte("Content-Transfer-Encoding: base64\r\n")) ||
		bytes.Contains(message, []byte("Hello, 世界")) ||
		!bytes.Contains(message, []byte("Message-ID: <00000000-0000-0000-0000-000000000001@smtp-platform.local>\r\n")) {
		t.Fatalf("message headers or encoding are incorrect: %q", message)
	}
	subject, err := submissionSubject(message)
	if err != nil || subject != submission.Subject {
		t.Fatalf("decoded subject=%q err=%v", subject, err)
	}
}

func TestSubmissionMessageFoldsGeneratedHeadersAndIndexesCanonicalMetadata(t *testing.T) {
	recipients := make([]string, maxSubmissionRecipients)
	for index := range recipients {
		recipients[index] = fmt.Sprintf("recipient-%03d@example.test", index)
	}
	submission, err := normalizeSubmission(submissionRequest{
		From:    "sender@example.test",
		To:      recipients,
		Subject: strings.Repeat("Résumé ", 100),
		Text:    "searchable body",
	})
	if err != nil {
		t.Fatal(err)
	}
	message, err := submissionMessage(submission, "canonical-id", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range bytes.Split(message, []byte("\r\n")) {
		if len(line) > 998 {
			t.Fatalf("generated header/body line exceeds RFC limit: %d bytes", len(line))
		}
	}
	if _, err := submissionSubject(message); err != nil {
		t.Fatalf("generated folded headers do not parse: %v", err)
	}
	metadata, err := indexedSubmissionMetadata(message)
	if err != nil {
		t.Fatalf("parse generated canonical message: %v", err)
	}
	if metadata["message_id"] != "canonical-id@smtp-platform.local" ||
		metadata["subject"] != submission.Subject ||
		metadata["from"].([]string)[0] != submission.From ||
		len(metadata["to"].([]string)) != len(recipients) ||
		metadata["body_text"].([]string)[0] != submission.Text {
		t.Fatalf("canonical indexed metadata does not match submission: %#v", metadata)
	}
}

func TestSubmissionMessageFoldsLongUnicodeSubjectWithoutChangingIt(t *testing.T) {
	submission, err := normalizeSubmission(submissionRequest{
		From:    "sender@example.test",
		To:      []string{"person@example.test"},
		Subject: strings.Repeat("界", 300),
		Text:    "body",
	})
	if err != nil {
		t.Fatal(err)
	}
	message, err := submissionMessage(submission, "long-unicode", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range bytes.Split(message, []byte("\r\n")) {
		if len(line) > 998 {
			t.Fatalf("generated line exceeds RFC limit: %d bytes", len(line))
		}
	}
	subject, err := submissionSubject(message)
	if err != nil || subject != submission.Subject {
		t.Fatalf("decoded subject length=%d err=%v", len(subject), err)
	}
}

func TestSubmissionKeepsCcAndBccSeparateAndNeverWritesBccHeader(t *testing.T) {
	submission, err := normalizeSubmission(submissionRequest{
		From: "sender@example.test",
		To:   []string{"to@example.test"},
		Cc:   []string{"cc@example.test"},
		Bcc:  []string{"hidden@example.test"},
		Text: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	message, err := submissionMessage(submission, "bcc-test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(message, []byte("Cc: cc@example.test\r\n")) ||
		bytes.Contains(message, []byte("Bcc:")) ||
		bytes.Contains(message, []byte("hidden@example.test")) {
		t.Fatalf("generated message leaked or omitted recipient headers: %q", message)
	}
	metadata, err := indexedSubmissionMetadata(message)
	if err != nil {
		t.Fatal(err)
	}
	if got := metadata["cc"].([]string); len(got) != 1 || got[0] != "cc@example.test" {
		t.Fatalf("indexed Cc metadata is incorrect: %#v", got)
	}
	if _, exists := metadata["bcc"]; exists {
		t.Fatalf("Bcc metadata must not be added to public message headers: %#v", metadata)
	}
	if len(submission.Bcc) != 1 || submission.Bcc[0] != "hidden@example.test" {
		t.Fatalf("envelope Bcc recipient was lost: %#v", submission.Bcc)
	}
}

func TestSubmissionBuildsAlternativeAndAttachmentMIMEWithoutLeakingBcc(t *testing.T) {
	attachmentContent := []byte{0, 1, 2, 0xfe, 0xff}
	submission, err := normalizeSubmission(submissionRequest{
		From:    "sender@example.test",
		To:      []string{"to@example.test"},
		Bcc:     []string{"hidden@example.test"},
		ReplyTo: "reply@example.test",
		Subject: "Hello, 世界",
		Text:    "Plain text",
		HTML:    "<p>HTML body</p>",
		Attachments: []submissionAttachmentRequest{{
			Filename:      "résumé.bin",
			ContentType:   "application/octet-stream",
			ContentBase64: base64.StdEncoding.EncodeToString(attachmentContent),
			ContentID:     "inline-part",
			Inline:        true,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	message, err := submissionMessage(submission, "mime-test", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(message, []byte("Bcc:")) || bytes.Contains(message, []byte("hidden@example.test")) {
		t.Fatalf("Bcc recipient leaked into RFC 5322 message: %q", message)
	}
	parsed, err := mail.ReadMessage(bytes.NewReader(message))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Header.Get("Reply-To") != "reply@example.test" {
		t.Fatalf("Reply-To header = %q", parsed.Header.Get("Reply-To"))
	}
	mediaType, parameters, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/mixed" {
		t.Fatalf("top-level MIME type=%q err=%v", mediaType, err)
	}
	mixed := multipart.NewReader(parsed.Body, parameters["boundary"])
	bodyPart, err := mixed.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	bodyType, bodyParameters, err := mime.ParseMediaType(bodyPart.Header.Get("Content-Type"))
	if err != nil || bodyType != "multipart/alternative" {
		t.Fatalf("body MIME type=%q err=%v", bodyType, err)
	}
	alternative := multipart.NewReader(bodyPart, bodyParameters["boundary"])
	textPart, err := alternative.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	text, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, textPart))
	if err != nil || string(text) != "Plain text" {
		t.Fatalf("plain alternative=%q err=%v", text, err)
	}
	htmlPart, err := alternative.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	html, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, htmlPart))
	if err != nil || string(html) != "<p>HTML body</p>" {
		t.Fatalf("HTML alternative=%q err=%v", html, err)
	}
	if _, err := alternative.NextPart(); !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected extra alternative part: %v", err)
	}
	attachment, err := mixed.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	_, dispositionParams, err := mime.ParseMediaType(attachment.Header.Get("Content-Disposition"))
	if err != nil || dispositionParams["filename"] != "résumé.bin" {
		t.Fatalf("attachment filename=%q err=%v", dispositionParams["filename"], err)
	}
	if attachment.Header.Get("Content-ID") != "<inline-part>" {
		t.Fatalf("attachment Content-ID=%q", attachment.Header.Get("Content-ID"))
	}
	decodedAttachment, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, attachment))
	if err != nil || !bytes.Equal(decodedAttachment, attachmentContent) {
		t.Fatalf("attachment bytes=%v err=%v", decodedAttachment, err)
	}
	metadata, err := indexedSubmissionMetadata(message)
	if err != nil {
		t.Fatal(err)
	}
	if got := metadata["body_text"].([]string); len(got) != 1 || got[0] != "Plain text" {
		t.Fatalf("indexed text body=%#v", got)
	}
	if got := metadata["body_html"].([]string); len(got) != 1 || got[0] != "<p>HTML body</p>" {
		t.Fatalf("indexed HTML body=%#v", got)
	}
	attachments := metadata["attachments"].([]map[string]any)
	if len(attachments) != 1 || attachments[0]["filename"] != "résumé.bin" ||
		attachments[0]["content_id"] != "inline-part" || attachments[0]["inline"] != true ||
		attachments[0]["decoded_size"] != len(attachmentContent) {
		t.Fatalf("indexed attachment metadata=%#v", attachments)
	}
}

func TestStoreDomainChallengeLooksUpVerificationRecord(t *testing.T) {
	store := NewStore()
	principal := store.Principal("domain-challenge-test")
	domain, err := store.AddDomain(principal, "example.test")
	if err != nil {
		t.Fatal(err)
	}
	token, err := store.Challenge(principal, domain.ID)
	if err != nil {
		t.Fatal(err)
	}
	resolver := fixedStoreTXTResolver{
		name:   "_smtp-platform-verification.example.test",
		values: []string{"smtp-platform-verification=" + sha256Hex(token)},
	}
	if err := store.CheckChallenge(principal, domain.ID, resolver); err != nil {
		t.Fatalf("check verification challenge: %v", err)
	}
}

func TestNormalizeSubmissionRejectsUnsafeInput(t *testing.T) {
	tests := []submissionRequest{
		{From: "sender@example.test\r\nBcc: other@example.test", To: []string{"person@example.test"}},
		{From: "sender@example.test", To: []string{"person@example.test\r\nBcc: other@example.test"}},
		{From: "not-an-address", To: []string{"person@example.test"}},
		{From: "sender@example.test", To: []string{"person@example.test", "PERSON@example.test"}},
		{From: "sender@example.test", To: []string{"person@example.test"}, Cc: []string{"PERSON@example.test"}},
		{From: "sender@example.test", To: []string{"person@example.test"}, Subject: "safe\r\nBcc: other@example.test"},
		{From: "sender@example.test", To: []string{"person@example.test"}, Text: "body\x00"},
	}
	for _, input := range tests {
		if _, err := normalizeSubmission(input); err == nil {
			t.Errorf("accepted unsafe submission: %#v", input)
		}
	}

	tooMany := make([]string, maxSubmissionRecipients+1)
	for index := range tooMany {
		tooMany[index] = "person" + strings.Repeat("a", index%2) + "@example.test"
	}
	if _, err := normalizeSubmission(submissionRequest{
		From: "sender@example.test",
		To:   tooMany,
	}); err == nil {
		t.Fatal("accepted too many recipients")
	}
}

func TestIdempotencyKeyValidation(t *testing.T) {
	for _, value := range []string{"submit-1", "request:alpha_2.3"} {
		if !validIdempotencyKey(value) {
			t.Errorf("rejected valid idempotency key %q", value)
		}
	}
	for _, value := range []string{"", "white space", "bad/key", "line\nbreak", strings.Repeat("a", 257)} {
		if validIdempotencyKey(value) {
			t.Errorf("accepted invalid idempotency key %q", value)
		}
	}
}

func TestSubmissionHandlerRequiresWriteScopeAndIdempotencyKey(t *testing.T) {
	store := NewStore()
	handler := Handler{Store: store, DevMode: true}.Routes()
	payload, err := json.Marshal(submissionRequest{
		From: "sender@example.test",
		To:   []string{"person@example.test"},
		Text: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodPost, "/v1/submissions", bytes.NewReader(payload))
	request.Header.Set("X-Dev-Subject", "submission-test")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("missing idempotency key returned %d: %s", response.Code, response.Body)
	}

	principal := store.Principal("read-only-submission-test")
	_, key, err := store.CreateKey(principal, "read-only", []string{"delivery:read"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodPost, "/v1/submissions", bytes.NewReader(payload))
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Idempotency-Key", "submit-1")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("read-only key returned %d: %s", response.Code, response.Body)
	}

	t.Setenv("SMTP_DELIVERY_ENABLED", "false")
	request = httptest.NewRequest(http.MethodPost, "/v1/submissions", bytes.NewReader(payload))
	request.Header.Set("X-Dev-Subject", "submission-test")
	request.Header.Set("Idempotency-Key", "submit-2")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured relay returned %d: %s", response.Code, response.Body)
	}
}

func TestSendingConfigReportsRelayReadinessWithoutReturningCredentials(t *testing.T) {
	t.Setenv("APP_ENVIRONMENT", "production")
	t.Setenv("SMTP_DELIVERY_ENABLED", "true")
	t.Setenv("SMTP_RELAY_HOST", "smtp.example.test")
	t.Setenv("SMTP_RELAY_PORT", "587")
	t.Setenv("SMTP_RELAY_USERNAME", "private-login")
	t.Setenv("SMTP_RELAY_PASSWORD", "private-password")
	t.Setenv("SMTP_RELAY_FROM", "sender@example.test")
	t.Setenv("SMTP_RELAY_TLS_MODE", "starttls_required")

	handler := Handler{Store: NewStore(), DevMode: true}.Routes()
	request := httptest.NewRequest(http.MethodGet, "/v1/sending/config", nil)
	request.Header.Set("X-Dev-Subject", "sending-config-test")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("sending config returned %d: %s", response.Code, response.Body)
	}
	if !strings.Contains(response.Body.String(), `"relay_ready":true`) ||
		!strings.Contains(response.Body.String(), `"from":"sender@example.test"`) ||
		!strings.Contains(response.Body.String(), `"relay_tls_mode":"starttls_required"`) ||
		strings.Contains(response.Body.String(), "private-login") ||
		strings.Contains(response.Body.String(), "private-password") {
		t.Fatalf("sending config leaked credentials or omitted readiness: %s", response.Body)
	}
}

func TestLocalMailpitRelayReadinessIsDevelopmentOnly(t *testing.T) {
	t.Setenv("SMTP_DELIVERY_ENABLED", "true")
	t.Setenv("SMTP_RELAY_HOST", "127.0.0.1")
	t.Setenv("SMTP_RELAY_PORT", "1025")
	t.Setenv("SMTP_RELAY_USERNAME", "")
	t.Setenv("SMTP_RELAY_PASSWORD", "")
	t.Setenv("SMTP_RELAY_FROM", "sender@example.test")
	t.Setenv("SMTP_RELAY_TLS_MODE", "none")

	t.Setenv("APP_ENVIRONMENT", "development")
	if !smtpRelayReady() {
		t.Fatal("local unauthenticated Mailpit relay should be ready in development")
	}

	t.Setenv("APP_ENVIRONMENT", "production")
	if smtpRelayReady() {
		t.Fatal("local unauthenticated Mailpit relay must not be ready in production")
	}

	t.Setenv("APP_ENVIRONMENT", "development")
	t.Setenv("SMTP_RELAY_HOST", "localhost")
	if smtpRelayReady() {
		t.Fatal("Mailpit relay must require the explicit loopback address")
	}
}

func TestSubmissionDeliveryModeSupportsDirectMXWithoutRelayCredentials(t *testing.T) {
	t.Setenv("SMTP_DELIVERY_ENABLED", "true")
	t.Setenv("SMTP_RELAY_HOST", "")
	t.Setenv("SMTP_RELAY_PORT", "")
	t.Setenv("SMTP_RELAY_USERNAME", "")
	t.Setenv("SMTP_RELAY_PASSWORD", "")
	t.Setenv("SMTP_RELAY_FROM", "")
	t.Setenv("SMTP_RELAY_TLS_MODE", "")
	t.Setenv("SMTP_DELIVERY_ALLOWLIST", "example.test")
	t.Setenv("SMTP_DKIM_KEY_DIR", "/run/secrets/dkim")
	if got := submissionDeliveryMode(); got != "direct_mx" {
		t.Fatalf("direct-MX mode=%q, want direct_mx", got)
	}
}

func TestEmailSendAliasUsesDurableQueueAndHonestAcceptanceStatus(t *testing.T) {
	t.Setenv("APP_ENVIRONMENT", "development")
	t.Setenv("SMTP_DELIVERY_ENABLED", "true")
	t.Setenv("SMTP_RELAY_HOST", "127.0.0.1")
	t.Setenv("SMTP_RELAY_PORT", "1025")
	t.Setenv("SMTP_RELAY_USERNAME", "")
	t.Setenv("SMTP_RELAY_PASSWORD", "")
	t.Setenv("SMTP_RELAY_FROM", "sender@example.test")
	t.Setenv("SMTP_RELAY_TLS_MODE", "none")
	t.Setenv("SMTP_DELIVERY_ALLOWLIST", "")
	t.Setenv("SMTP_DKIM_KEY_DIR", "")
	handler := Handler{Store: NewStore(), DevMode: true}.Routes()
	body := `{"from":"sender@example.test","to":["person@example.test"],"subject":"test","text":"body","html":"<p>body</p>","attachments":[]}`

	for _, path := range []string{"/v1/emails/send", "/v1/submissions"} {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		request.Header.Set("X-Dev-Subject", "email-send-alias-test")
		request.Header.Set("Idempotency-Key", "alias-test-"+strings.ReplaceAll(path, "/", "-"))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s without PostgreSQL returned %d: %s", path, response.Code, response.Body)
		}

		if !strings.Contains(strings.ToLower(response.Body.String()), "submission_unavailable") {
			t.Fatalf("%s did not report durable queue unavailability: %s", path, response.Body)
		}
	}
}

func TestAuthenticatedRelayRequiresExplicitTlsModeForCustomPort(t *testing.T) {
	t.Setenv("SMTP_DELIVERY_ENABLED", "true")
	t.Setenv("SMTP_RELAY_HOST", "relay.example.test")
	t.Setenv("SMTP_RELAY_PORT", "2526")
	t.Setenv("SMTP_RELAY_USERNAME", "relay-user")
	t.Setenv("SMTP_RELAY_PASSWORD", "relay-password")
	t.Setenv("SMTP_RELAY_FROM", "sender@example.test")
	t.Setenv("SMTP_RELAY_TLS_MODE", "")
	if smtpRelayReady() {
		t.Fatal("custom relay port without an explicit TLS mode must not be ready")
	}

	t.Setenv("SMTP_RELAY_TLS_MODE", "starttls_required")
	if !smtpRelayReady() {
		t.Fatal("custom relay with explicit required STARTTLS should be ready")
	}
	t.Setenv("SMTP_RELAY_TLS_MODE", "none")
	if smtpRelayReady() {
		t.Fatal("authenticated relays must never allow plaintext")
	}
}

func TestSubmissionHandlerReportsMissingQueue(t *testing.T) {
	handler := Handler{Store: NewStore(), DevMode: true}.Routes()
	request := httptest.NewRequest(
		http.MethodGet,
		"/v1/submissions",
		nil,
	)
	request.Header.Set("X-Dev-Subject", "submission-list-test")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing queue returned %d: %s", response.Code, response.Body)
	}
}

func TestDashboardResourceJSONUsesSnakeCase(t *testing.T) {
	store := NewStore()
	principal := store.Principal("dashboard-json-test")
	if _, err := store.AddDomain(principal, "example.test"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.CreateKey(principal, "dashboard", []string{"delivery:read"}, nil); err != nil {
		t.Fatal(err)
	}
	handler := Handler{Store: store, DevMode: true}.Routes()

	domainRequest := httptest.NewRequest(http.MethodGet, "/v1/domains", nil)
	domainRequest.Header.Set("X-Dev-Subject", "dashboard-json-test")
	domainResponse := httptest.NewRecorder()
	handler.ServeHTTP(domainResponse, domainRequest)
	var domains struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(domainResponse.Body.Bytes(), &domains); err != nil {
		t.Fatal(err)
	}
	if domainResponse.Code != http.StatusOK || len(domains.Items) != 1 ||
		domains.Items[0]["id"] == nil || domains.Items[0]["domain"] != "example.test" {
		t.Fatalf("unexpected domain response: %s", domainResponse.Body)
	}

	keyRequest := httptest.NewRequest(http.MethodGet, "/v1/api-keys", nil)
	keyRequest.Header.Set("X-Dev-Subject", "dashboard-json-test")
	keyResponse := httptest.NewRecorder()
	handler.ServeHTTP(keyResponse, keyRequest)
	var keys struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(keyResponse.Body.Bytes(), &keys); err != nil {
		t.Fatal(err)
	}
	if keyResponse.Code != http.StatusOK || len(keys.Items) != 1 ||
		keys.Items[0]["id"] == nil || keys.Items[0]["prefix"] == nil ||
		keys.Items[0]["TenantID"] != nil || keys.Items[0]["tenant_id"] != nil {
		t.Fatalf("unexpected API key response: %s", keyResponse.Body)
	}
}

func TestPostgreSQLSubmissionQueueIntegration(t *testing.T) {
	databaseURL := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if databaseURL == "" {
		t.Skip("set TEST_DATABASE_URL to an isolated database with migrations applied")
	}
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal("invalid TEST_DATABASE_URL")
	}
	if !strings.Contains(strings.ToLower(config.ConnConfig.Database), "test") {
		t.Fatal("TEST_DATABASE_URL must identify an isolated test database")
	}
	config.MaxConns = 3
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal("connect to isolated PostgreSQL test database")
	}
	t.Cleanup(pool.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pool.Ping(ctx); err != nil {
		t.Fatal("ping isolated PostgreSQL test database")
	}

	id, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	repository := NewPostgreSQLRepository(pool)
	tenantID := insertTestTenant(t, ctx, pool, "submission integration tenant")
	userID := insertTestUser(t, ctx, pool, tenantID, "submission-integration-user-"+id)
	principal := Principal{
		TenantID: tenantID,
		UserID:   userID,
		durable:  true,
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		cleanupTestIdentity(t, cleanupCtx, pool, []string{tenantID}, []string{userID})
	})
	idempotencyKey := "integration-" + id
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if _, err := pool.Exec(cleanupCtx, `
			DELETE FROM mail_messages
			WHERE id IN (
				SELECT message_id FROM mail_idempotency
				WHERE scope = $1 AND idempotency_key = $2
			)
		`, "api:"+principal.TenantID, idempotencyKey); err != nil {
			t.Errorf("clean up queued submission: %v", err)
		}
	})

	submission, err := normalizeSubmission(submissionRequest{
		From:    "sender@example.test",
		To:      []string{"person@example.test", "other@example.test"},
		Subject: "Durable submission",
		Text:    "Queue contract test",
		HTML:    "<p>Queue contract test</p>",
		Attachments: []submissionAttachmentRequest{{
			Filename:      "fixture.txt",
			ContentType:   "text/plain",
			ContentBase64: base64.StdEncoding.EncodeToString([]byte("attachment bytes")),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := repository.EnqueueSubmission(ctx, principal, idempotencyKey, submission); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unverified sender domain enqueue error=%v, want forbidden", err)
	}
	domain, err := repository.CreateDomain(ctx, principal, "example.test")
	if err != nil {
		t.Fatalf("create test sender domain: %v", err)
	}
	challenge, err := repository.CreateDomainChallenge(ctx, principal, domain.ID)
	if err != nil {
		t.Fatalf("create sender verification challenge: %v", err)
	}
	resolver := fixedVerificationTXTResolver{
		name:  "_smtp-platform-verification.example.test",
		value: challenge.RecordValue,
	}
	if err := repository.CheckDomainChallenge(ctx, principal, domain.ID, resolver); err != nil {
		t.Fatalf("verify sender domain: %v", err)
	}
	first, created, err := repository.EnqueueSubmission(ctx, principal, idempotencyKey, submission)
	if err != nil || !created || first.Status != "queued" {
		t.Fatalf("first enqueue=%#v created=%t err=%v", first, created, err)
	}
	var schemaVersion int16
	var parsedMetadata map[string]any
	var queuedTenantID, senderDomain, deliveryMode, dkimKeyRef string
	if err := pool.QueryRow(ctx, `
		SELECT message_schema_version, parsed_metadata, tenant_id::text,
		       sender_domain, delivery_mode, dkim_key_ref
		FROM mail_messages WHERE id = $1
	`, first.ID).Scan(&schemaVersion, &parsedMetadata, &queuedTenantID, &senderDomain, &deliveryMode, &dkimKeyRef); err != nil {
		t.Fatalf("read canonical queued metadata: %v", err)
	}
	if schemaVersion != 1 || parsedMetadata["subject"] != submission.Subject ||
		parsedMetadata["message_id"] != first.ID+"@smtp-platform.local" ||
		parsedMetadata["body_html"] == nil || parsedMetadata["attachments"] == nil {
		t.Fatalf("canonical queued metadata=%#v schema=%d", parsedMetadata, schemaVersion)
	}
	var storedMessage []byte
	if err := pool.QueryRow(ctx, "SELECT body FROM mail_messages WHERE id = $1", first.ID).Scan(&storedMessage); err != nil {
		t.Fatalf("read stored canonical MIME message: %v", err)
	}
	if !bytes.Contains(storedMessage, []byte("multipart/mixed")) ||
		!bytes.Contains(storedMessage, []byte("multipart/alternative")) ||
		bytes.Contains(storedMessage, []byte("Bcc:")) {
		t.Fatalf("stored MIME message is incomplete or leaks Bcc: %q", storedMessage)
	}
	if queuedTenantID != principal.TenantID || senderDomain != "example.test" ||
		deliveryMode != "direct_mx" || dkimKeyRef != "secret-manager://dkim/example.test" {
		t.Fatalf("queued tenant delivery metadata=%q %q %q %q", queuedTenantID, senderDomain, deliveryMode, dkimKeyRef)
	}
	var deliveryID int64
	if err := pool.QueryRow(ctx, `
		SELECT id FROM mail_recipient_deliveries
		WHERE message_id = $1 ORDER BY id LIMIT 1
	`, first.ID).Scan(&deliveryID); err != nil {
		t.Fatalf("read recipient delivery fixture: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO mail_recipient_attempts
		  (delivery_id, attempt_number, started_at, finished_at, outcome, smtp_code)
		VALUES ($1, 1, NOW(), NOW(), 'accepted_by_remote', 250)
	`, deliveryID); err != nil {
		t.Fatalf("insert SMTP delivery attempt fixture: %v", err)
	}
	attempts, err := repository.ListSubmissionAttempts(ctx, principal, first.ID)
	if err != nil || len(attempts) != 1 || attempts[0].Outcome != "accepted_by_remote" ||
		attempts[0].Recipient == "" || attempts[0].SMTPCode == nil || *attempts[0].SMTPCode != 250 {
		t.Fatalf("submission attempts=%#v err=%v", attempts, err)
	}
	replayed, created, err := repository.EnqueueSubmission(ctx, principal, idempotencyKey, submission)
	if err != nil || created || replayed.ID != first.ID {
		t.Fatalf("replayed enqueue=%#v created=%t err=%v", replayed, created, err)
	}
	changed := submission
	changed.Subject = "Different content"
	if _, _, err := repository.EnqueueSubmission(ctx, principal, idempotencyKey, changed); err != errIdempotencyConflict {
		t.Fatalf("expected idempotency conflict, got %v", err)
	}
	items, err := repository.ListSubmissions(ctx, principal, 20)
	if err != nil || len(items) != 1 || items[0].ID != first.ID || items[0].Subject != submission.Subject {
		t.Fatalf("submission history=%#v err=%v", items, err)
	}
	otherTenant := Principal{TenantID: "other-" + id}
	if _, err := repository.GetSubmission(ctx, otherTenant, first.ID); err != ErrNotFound {
		t.Fatalf("cross-tenant submission lookup returned %v", err)
	}
	if _, err := repository.ListSubmissionAttempts(ctx, otherTenant, first.ID); err != ErrNotFound {
		t.Fatalf("cross-tenant activity lookup returned %v", err)
	}
	if _, err := repository.ListSubmissionRecipients(ctx, otherTenant, first.ID); err != ErrNotFound {
		t.Fatalf("cross-tenant recipient lookup returned %v", err)
	}
	recipients, err := repository.ListSubmissionRecipients(ctx, principal, first.ID)
	if err != nil || len(recipients) != 2 || recipients[0].State != "pending" ||
		recipients[0].AttemptCount != 0 {
		t.Fatalf("submission recipients=%#v err=%v", recipients, err)
	}
}

func TestSubmissionAttemptsRejectsInvalidIDsAndMissingQueue(t *testing.T) {
	handler := Handler{Store: NewStore(), DevMode: true}.Routes()

	request := httptest.NewRequest(http.MethodGet, "/v1/submissions/not-a-uuid/attempts", nil)
	request.Header.Set("X-Dev-Subject", "activity-test")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid submission ID status=%d, want %d", response.Code, http.StatusBadRequest)
	}

	request = httptest.NewRequest(
		http.MethodGet,
		"/v1/submissions/00000000-0000-4000-8000-000000000001/attempts",
		nil,
	)
	request.Header.Set("X-Dev-Subject", "activity-test")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing PostgreSQL status=%d, want %d", response.Code, http.StatusServiceUnavailable)
	}

	for _, path := range []string{
		"/v1/emails",
		"/v1/emails/00000000-0000-4000-8000-000000000001",
		"/v1/emails/00000000-0000-4000-8000-000000000001/events",
		"/v1/emails/00000000-0000-4000-8000-000000000001/recipients",
	} {
		request = httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("X-Dev-Subject", "activity-test")
		response = httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s without PostgreSQL returned %d: %s", path, response.Code, response.Body)
		}
	}

	request = httptest.NewRequest(http.MethodGet, "/v1/emails/not-a-uuid", nil)
	request.Header.Set("X-Dev-Subject", "activity-test")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid email ID status=%d, want %d", response.Code, http.StatusBadRequest)
	}
}
