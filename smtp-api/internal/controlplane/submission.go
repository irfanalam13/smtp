package controlplane

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/http"
	"net/mail"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	maxSubmissionBytes           = 10 * 1024 * 1024
	maxSubmissionRecipients      = 100
	maxSubmissionAttachments     = 25
	maxSubmissionAttachmentBytes = 7 * 1024 * 1024
	maxIndexedBodyTextBytes      = 64 * 1024
	maxIndexedMetadataBytes      = 768 * 1024
)

type submissionAttachmentRequest struct {
	Filename      string `json:"filename"`
	ContentType   string `json:"content_type"`
	ContentBase64 string `json:"content_base64"`
	ContentID     string `json:"content_id,omitempty"`
	Inline        bool   `json:"inline,omitempty"`
}

type submissionRequest struct {
	From        string                        `json:"from"`
	To          []string                      `json:"to"`
	Cc          []string                      `json:"cc"`
	Bcc         []string                      `json:"bcc"`
	ReplyTo     string                        `json:"reply_to"`
	Subject     string                        `json:"subject"`
	Text        string                        `json:"text"`
	HTML        string                        `json:"html"`
	Attachments []submissionAttachmentRequest `json:"attachments"`
}

type normalizedAttachment struct {
	Filename    string
	ContentType string
	Content     []byte
	ContentID   string
	Inline      bool
}

type normalizedSubmission struct {
	From        string
	To          []string
	Cc          []string
	Bcc         []string
	ReplyTo     string
	Subject     string
	Text        string
	HTML        string
	Attachments []normalizedAttachment
}

type Submission struct {
	ID        string    `json:"id"`
	From      string    `json:"from"`
	To        []string  `json:"to"`
	Cc        []string  `json:"cc"`
	Bcc       []string  `json:"bcc"`
	Subject   string    `json:"subject"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

func normalizeSubmission(input submissionRequest) (normalizedSubmission, error) {
	from := strings.TrimSpace(input.From)
	if !validSubmissionAddress(from) {
		return normalizedSubmission{}, ErrInvalid
	}
	if len(input.To)+len(input.Cc)+len(input.Bcc) == 0 ||
		len(input.To)+len(input.Cc)+len(input.Bcc) > maxSubmissionRecipients {
		return normalizedSubmission{}, ErrInvalid
	}

	recipients := make([]string, 0, len(input.To)+len(input.Cc)+len(input.Bcc))
	seen := make(map[string]struct{}, len(input.To))
	normalizeRecipients := func(input []string) ([]string, error) {
		result := make([]string, 0, len(input))
		for _, raw := range input {
			recipient := strings.TrimSpace(raw)
			if !validSubmissionAddress(recipient) {
				return nil, ErrInvalid
			}
			key := strings.ToLower(recipient)
			if _, exists := seen[key]; exists {
				return nil, ErrInvalid
			}
			seen[key] = struct{}{}
			recipients = append(recipients, recipient)
			result = append(result, recipient)
		}
		return result, nil
	}
	to, err := normalizeRecipients(input.To)
	if err != nil {
		return normalizedSubmission{}, err
	}
	cc, err := normalizeRecipients(input.Cc)
	if err != nil {
		return normalizedSubmission{}, err
	}
	bcc, err := normalizeRecipients(input.Bcc)
	if err != nil {
		return normalizedSubmission{}, err
	}

	subject := strings.TrimSpace(input.Subject)
	if len(subject) > 900 || strings.IndexFunc(subject, unicode.IsControl) >= 0 {
		return normalizedSubmission{}, ErrInvalid
	}
	if (!utf8.ValidString(input.Text) || strings.ContainsRune(input.Text, '\x00')) ||
		(!utf8.ValidString(input.HTML) || strings.ContainsRune(input.HTML, '\x00')) {
		return normalizedSubmission{}, ErrInvalid
	}
	replyTo := strings.TrimSpace(input.ReplyTo)
	if replyTo != "" && !validSubmissionAddress(replyTo) {
		return normalizedSubmission{}, ErrInvalid
	}
	if len(input.Attachments) > maxSubmissionAttachments {
		return normalizedSubmission{}, ErrInvalid
	}
	attachments := make([]normalizedAttachment, 0, len(input.Attachments))
	totalAttachmentBytes := 0
	for _, attachment := range input.Attachments {
		filename := strings.TrimSpace(attachment.Filename)
		contentType := strings.TrimSpace(attachment.ContentType)
		contentID := strings.TrimSpace(attachment.ContentID)
		if !validAttachmentFilename(filename) || len(filename) > 255 ||
			strings.IndexFunc(filename, unicode.IsControl) >= 0 ||
			!validContentID(contentID, attachment.Inline) {
			return normalizedSubmission{}, ErrInvalid
		}
		mediaType, parameters, err := mime.ParseMediaType(contentType)
		if err != nil || mediaType == "" || strings.HasPrefix(strings.ToLower(mediaType), "multipart/") {
			return normalizedSubmission{}, ErrInvalid
		}
		contentType = mime.FormatMediaType(mediaType, parameters)
		decoded, err := base64.StdEncoding.Strict().DecodeString(attachment.ContentBase64)
		if err != nil || len(decoded) > maxSubmissionAttachmentBytes ||
			totalAttachmentBytes > maxSubmissionAttachmentBytes-len(decoded) {
			return normalizedSubmission{}, ErrInvalid
		}
		totalAttachmentBytes += len(decoded)
		attachments = append(attachments, normalizedAttachment{
			Filename: filename, ContentType: contentType, Content: decoded,
			ContentID: contentID, Inline: attachment.Inline,
		})
	}
	text := strings.ReplaceAll(input.Text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.ReplaceAll(text, "\n", "\r\n")
	html := strings.ReplaceAll(input.HTML, "\r\n", "\n")
	html = strings.ReplaceAll(html, "\r", "\n")
	html = strings.ReplaceAll(html, "\n", "\r\n")
	return normalizedSubmission{
		From: from, To: to, Cc: cc, Bcc: bcc, ReplyTo: replyTo,
		Subject: subject, Text: text, HTML: html, Attachments: attachments,
	}, nil
}

func validSubmissionAddress(value string) bool {
	if value == "" || len(value) > 320 || !utf8.ValidString(value) ||
		strings.ContainsAny(value, "\r\n") || strings.Count(value, "@") != 1 {
		return false
	}
	for _, character := range value {
		if character < '!' || character > '~' {
			return false
		}
	}
	parsed, err := mail.ParseAddress(value)
	return err == nil && parsed.Address == value && len(value) <= 320
}

func validIdempotencyKey(value string) bool {
	if len(value) == 0 || len(value) > 256 {
		return false
	}
	for _, r := range value {
		if !(r == '-' || r == '_' || r == '.' || r == ':' ||
			r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return true
}

func submissionFingerprint(submission normalizedSubmission) ([]byte, error) {
	canonical, err := json.Marshal(submission)
	if err != nil {
		return nil, fmt.Errorf("encode normalized submission: %w", err)
	}
	fingerprint := sha256.Sum256(canonical)
	return fingerprint[:], nil
}

func validAttachmentFilename(value string) bool {
	return value != "" && value != "." && value != ".." &&
		!strings.ContainsAny(value, `/\`) && utf8.ValidString(value)
}

func validContentID(value string, inline bool) bool {
	if value == "" {
		return !inline
	}
	if len(value) > 200 || strings.ContainsAny(value, "<>\r\n\t ") {
		return false
	}
	for _, character := range value {
		if character < '!' || character > '~' {
			return false
		}
	}
	return true
}

type messageBody struct {
	contentType      string
	transferEncoding string
	content          []byte
}

func submissionMessage(submission normalizedSubmission, messageID string, now time.Time) ([]byte, error) {
	subject := encodeSubmissionSubject(submission.Subject)
	body, err := buildSubmissionBody(submission)
	if err != nil {
		return nil, fmt.Errorf("build canonical message body: %w", err)
	}
	var message bytes.Buffer
	writeFoldedHeader(&message, "From", submission.From)
	if len(submission.To) > 0 {
		writeFoldedHeader(&message, "To", strings.Join(submission.To, ", "))
	}
	if len(submission.Cc) > 0 {
		writeFoldedHeader(&message, "Cc", strings.Join(submission.Cc, ", "))
	}
	if submission.ReplyTo != "" {
		writeFoldedHeader(&message, "Reply-To", submission.ReplyTo)
	}
	writeFoldedHeader(&message, "Date", now.UTC().Format(time.RFC1123Z))
	writeFoldedHeader(&message, "Message-ID", "<"+messageID+"@smtp-platform.local>")
	writeFoldedHeader(&message, "Subject", subject)
	message.WriteString("MIME-Version: 1.0\r\n")
	if len(submission.Attachments) == 0 {
		writeFoldedHeader(&message, "Content-Type", body.contentType)
		if body.transferEncoding != "" {
			writeFoldedHeader(&message, "Content-Transfer-Encoding", body.transferEncoding)
		}
		message.WriteString("\r\n")
		message.Write(body.content)
		return message.Bytes(), nil
	}

	var mixed bytes.Buffer
	writer := multipart.NewWriter(&mixed)
	writeFoldedHeader(&message, "Content-Type", `multipart/mixed; boundary="`+writer.Boundary()+`"`)
	message.WriteString("\r\n")
	bodyHeader := make(textproto.MIMEHeader)
	bodyHeader.Set("Content-Type", body.contentType)
	if body.transferEncoding != "" {
		bodyHeader.Set("Content-Transfer-Encoding", body.transferEncoding)
	}
	part, err := writer.CreatePart(bodyHeader)
	if err != nil {
		return nil, fmt.Errorf("create message body part: %w", err)
	}
	if _, err := part.Write(body.content); err != nil {
		return nil, fmt.Errorf("write message body part: %w", err)
	}
	for _, attachment := range submission.Attachments {
		header := make(textproto.MIMEHeader)
		header.Set("Content-Type", attachment.ContentType)
		header.Set("Content-Transfer-Encoding", "base64")
		disposition := "attachment"
		if attachment.Inline {
			disposition = "inline"
		}
		header.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{
			"filename": attachment.Filename,
		}))
		if attachment.ContentID != "" {
			header.Set("Content-ID", "<"+attachment.ContentID+">")
		}
		part, err := writer.CreatePart(header)
		if err != nil {
			return nil, fmt.Errorf("create attachment MIME part: %w", err)
		}
		if err := writeBase64Lines(part, attachment.Content); err != nil {
			return nil, fmt.Errorf("write attachment MIME part: %w", err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("finish multipart message: %w", err)
	}
	message.Write(mixed.Bytes())
	return message.Bytes(), nil
}

func encodeSubmissionSubject(subject string) string {
	if !strings.ContainsFunc(subject, func(character rune) bool { return character > 127 }) {
		return subject
	}
	const maxChunkBytes = 24
	words := make([]string, 0, len(subject)/maxChunkBytes+1)
	var chunk strings.Builder
	chunkBytes := 0
	flush := func() {
		if chunk.Len() == 0 {
			return
		}
		words = append(words, mime.BEncoding.Encode("UTF-8", chunk.String()))
		chunk.Reset()
		chunkBytes = 0
	}
	for _, character := range subject {
		size := len(string(character))
		if chunkBytes+size > maxChunkBytes {
			flush()
		}
		chunk.WriteRune(character)
		chunkBytes += size
	}
	flush()
	return strings.Join(words, " ")
}

func buildSubmissionBody(submission normalizedSubmission) (messageBody, error) {
	textType := "text/plain; charset=utf-8"
	htmlType := "text/html; charset=utf-8"
	switch {
	case submission.Text != "" && submission.HTML != "":
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		textPart, err := writer.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {textType},
			"Content-Transfer-Encoding": {"base64"},
		})
		if err != nil {
			return messageBody{}, err
		}
		if err := writeBase64Lines(textPart, []byte(submission.Text)); err != nil {
			return messageBody{}, err
		}
		htmlPart, err := writer.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {htmlType},
			"Content-Transfer-Encoding": {"base64"},
		})
		if err != nil {
			return messageBody{}, err
		}
		if err := writeBase64Lines(htmlPart, []byte(submission.HTML)); err != nil {
			return messageBody{}, err
		}
		if err := writer.Close(); err != nil {
			return messageBody{}, err
		}
		return messageBody{
			contentType: `multipart/alternative; boundary="` + writer.Boundary() + `"`,
			content:     body.Bytes(),
		}, nil
	case submission.HTML != "":
		content, err := encodedMIMEBody([]byte(submission.HTML))
		if err != nil {
			return messageBody{}, err
		}
		return messageBody{
			contentType: htmlType, transferEncoding: "base64",
			content: content,
		}, nil
	default:
		content, err := encodedMIMEBody([]byte(submission.Text))
		if err != nil {
			return messageBody{}, err
		}
		return messageBody{
			contentType: textType, transferEncoding: "base64",
			content: content,
		}, nil
	}
}

func encodedMIMEBody(content []byte) ([]byte, error) {
	var encoded bytes.Buffer
	if err := writeBase64Lines(&encoded, content); err != nil {
		return nil, err
	}
	return encoded.Bytes(), nil
}

func writeBase64Lines(writer io.Writer, content []byte) error {
	encoded := base64.StdEncoding.EncodeToString(content)
	for len(encoded) > 0 {
		lineLength := min(76, len(encoded))
		if _, err := io.WriteString(writer, encoded[:lineLength]+"\r\n"); err != nil {
			return err
		}
		encoded = encoded[lineLength:]
	}
	return nil
}

func writeFoldedHeader(message *bytes.Buffer, name, value string) {
	line := name + ":"
	for _, word := range strings.Fields(value) {
		if len(line)+1+len(word) > 78 && line != name+":" {
			message.WriteString(line)
			message.WriteString("\r\n ")
			line = word
		} else if line == name+":" {
			line += " " + word
		} else {
			line += " " + word
		}
	}
	message.WriteString(line)
	message.WriteString("\r\n")
}

func indexedSubmissionMetadata(message []byte) (map[string]any, error) {
	parsed, err := mail.ReadMessage(bytes.NewReader(message))
	if err != nil {
		return nil, fmt.Errorf("parse generated submission headers: %w", err)
	}
	from, err := mail.ParseAddressList(parsed.Header.Get("From"))
	if err != nil || len(from) != 1 {
		return nil, fmt.Errorf("parse generated submission sender: invalid From header")
	}
	to, err := parseOptionalAddressList(parsed.Header.Get("To"))
	if err != nil || len(to) > maxSubmissionRecipients {
		return nil, fmt.Errorf("parse generated submission recipients: invalid To header")
	}
	cc, err := parseOptionalAddressList(parsed.Header.Get("Cc"))
	if err != nil || len(to)+len(cc) > maxSubmissionRecipients {
		return nil, fmt.Errorf("parse generated submission recipients: invalid Cc header")
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(parsed.Header.Get("Subject"))
	if err != nil {
		return nil, fmt.Errorf("decode generated submission subject: %w", err)
	}
	messageID := strings.TrimSpace(parsed.Header.Get("Message-ID"))
	messageID = strings.TrimSuffix(strings.TrimPrefix(messageID, "<"), ">")
	if messageID == "" {
		return nil, fmt.Errorf("parse generated submission message ID: missing Message-ID")
	}
	indexedBody := indexedMIMEBody{}
	if err := collectIndexedMIME(
		parsed.Header.Get("Content-Type"),
		parsed.Header.Get("Content-Transfer-Encoding"),
		"",
		"",
		parsed.Body,
		0,
		&indexedBody,
	); err != nil {
		return nil, fmt.Errorf("parse generated submission body: %w", err)
	}
	recipients := make([]string, 0, len(to))
	for _, recipient := range to {
		recipients = append(recipients, recipient.Address)
	}
	ccRecipients := make([]string, 0, len(cc))
	for _, recipient := range cc {
		ccRecipients = append(ccRecipients, recipient.Address)
	}
	return map[string]any{
		"subject":        subject,
		"message_id":     messageID,
		"in_reply_to":    nil,
		"references":     []string{},
		"from":           []string{from[0].Address},
		"to":             recipients,
		"cc":             ccRecipients,
		"reply_to":       parsed.Header.Get("Reply-To"),
		"body_text":      indexedBody.text,
		"body_html":      indexedBody.html,
		"attachments":    indexedBody.attachments,
		"parse_warnings": 0,
	}, nil
}

type indexedMIMEBody struct {
	text        []string
	html        []string
	attachments []map[string]any
	textBytes   int
}

func collectIndexedMIME(
	contentType string,
	transferEncoding string,
	disposition string,
	contentID string,
	body io.Reader,
	depth int,
	index *indexedMIMEBody,
) error {
	if depth > 16 {
		return errors.New("MIME nesting exceeds the supported limit")
	}
	mediaType, parameters, err := mime.ParseMediaType(contentType)
	if err != nil {
		return fmt.Errorf("invalid MIME content type: %w", err)
	}
	mediaType = strings.ToLower(mediaType)
	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := parameters["boundary"]
		if boundary == "" {
			return errors.New("multipart content has no boundary")
		}
		reader := multipart.NewReader(body, boundary)
		for {
			part, err := reader.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("read multipart entity: %w", err)
			}
			partType := part.Header.Get("Content-Type")
			if partType == "" {
				partType = "text/plain"
			}
			partDisposition, partParameters, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
			if err != nil && part.Header.Get("Content-Disposition") != "" {
				return fmt.Errorf("parse MIME disposition: %w", err)
			}
			filename := partParameters["filename"]
			partContentID := strings.Trim(part.Header.Get("Content-ID"), "<>")
			isAttachment := strings.EqualFold(partDisposition, "attachment") ||
				filename != "" || partContentID != ""
			if isAttachment {
				decodedSize, err := decodedMIMEBodySize(
					part.Header.Get("Content-Transfer-Encoding"), part,
				)
				if err != nil {
					return err
				}
				if len(index.attachments) >= maxSubmissionAttachments {
					return errors.New("too many MIME attachments")
				}
				inline := strings.EqualFold(partDisposition, "inline")
				index.attachments = append(index.attachments, map[string]any{
					"filename":     optionalString(filename),
					"content_type": partType,
					"content_id":   optionalString(partContentID),
					"inline":       inline,
					"decoded_size": decodedSize,
				})
				continue
			}
			if err := collectIndexedMIME(
				partType, part.Header.Get("Content-Transfer-Encoding"),
				partDisposition, partContentID, part, depth+1, index,
			); err != nil {
				return err
			}
		}
		return nil
	}
	if strings.EqualFold(disposition, "attachment") || contentID != "" {
		decodedSize, err := decodedMIMEBodySize(transferEncoding, body)
		if err != nil {
			return err
		}
		index.attachments = append(index.attachments, map[string]any{
			"filename": nil, "content_type": mediaType, "content_id": optionalString(contentID),
			"inline": strings.EqualFold(disposition, "inline"), "decoded_size": decodedSize,
		})
		return nil
	}
	if mediaType != "text/plain" && mediaType != "text/html" {
		return nil
	}
	decoder, err := decodedMIMEReader(transferEncoding, body)
	if err != nil {
		return err
	}
	remaining := maxIndexedBodyTextBytes - index.textBytes
	if remaining <= 0 {
		return nil
	}
	content, err := io.ReadAll(io.LimitReader(decoder, int64(remaining+1)))
	if err != nil {
		return fmt.Errorf("decode text MIME part: %w", err)
	}
	if len(content) > remaining {
		content = content[:remaining]
		for !utf8.Valid(content) {
			content = content[:len(content)-1]
		}
	}
	if !utf8.Valid(content) {
		return errors.New("text MIME part is not valid UTF-8")
	}
	index.textBytes += len(content)
	if mediaType == "text/html" {
		index.html = append(index.html, string(content))
	} else {
		index.text = append(index.text, string(content))
	}
	return nil
}

func decodedMIMEReader(transferEncoding string, body io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(transferEncoding)) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, body), nil
	case "quoted-printable":
		return quotedprintable.NewReader(body), nil
	case "", "7bit", "8bit", "binary":
		return body, nil
	default:
		return nil, fmt.Errorf("unsupported MIME transfer encoding %q", transferEncoding)
	}
}

func decodedMIMEBodySize(transferEncoding string, body io.Reader) (int, error) {
	reader, err := decodedMIMEReader(transferEncoding, body)
	if err != nil {
		return 0, err
	}
	content, err := io.ReadAll(io.LimitReader(reader, maxSubmissionAttachmentBytes+1))
	if err != nil {
		return 0, fmt.Errorf("decode MIME attachment: %w", err)
	}
	if len(content) > maxSubmissionAttachmentBytes {
		return 0, errors.New("MIME attachment exceeds the supported size")
	}
	return len(content), nil
}

func optionalString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func parseOptionalAddressList(value string) ([]*mail.Address, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	return mail.ParseAddressList(value)
}

func submissionSubject(message []byte) (string, error) {
	parsed, err := mail.ReadMessage(bytes.NewReader(message))
	if err != nil {
		return "", fmt.Errorf("parse queued submission headers: %w", err)
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(parsed.Header.Get("Subject"))
	if err != nil {
		return "", fmt.Errorf("decode queued submission subject: %w", err)
	}
	return subject, nil
}

func (h Handler) sendingConfig(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.principal(w, r, "delivery:read"); !ok {
		return
	}
	from := strings.TrimSpace(os.Getenv("SMTP_RELAY_FROM"))
	JSON(w, http.StatusOK, map[string]any{
		"relay_ready":    smtpRelayReady(),
		"delivery_mode":  submissionDeliveryMode(),
		"from":           from,
		"relay_tls_mode": relayTLSMode(),
	})
}

// submissionDeliveryMode is deliberately server-only: callers cannot choose a
// transport. This prevents a direct-MX failure from becoming an implicit relay.
func submissionDeliveryMode() string {
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("SMTP_DELIVERY_ENABLED")), "true") {
		return ""
	}
	if smtpRelayReady() {
		if strings.EqualFold(strings.TrimSpace(os.Getenv("APP_ENVIRONMENT")), "development") &&
			strings.TrimSpace(os.Getenv("SMTP_RELAY_HOST")) == "127.0.0.1" &&
			strings.TrimSpace(os.Getenv("SMTP_RELAY_PORT")) == "1025" {
			return "mailpit"
		}
		return "relay"
	}
	// A direct-MX deployment must not carry a partial relay configuration.
	for _, name := range []string{"SMTP_RELAY_HOST", "SMTP_RELAY_PORT", "SMTP_RELAY_USERNAME", "SMTP_RELAY_PASSWORD", "SMTP_RELAY_FROM", "SMTP_RELAY_TLS_MODE"} {
		if strings.TrimSpace(os.Getenv(name)) != "" {
			return ""
		}
	}
	if strings.TrimSpace(os.Getenv("SMTP_DELIVERY_ALLOWLIST")) == "" ||
		strings.TrimSpace(os.Getenv("SMTP_DKIM_KEY_DIR")) == "" {
		return ""
	}
	return "direct_mx"
}

func smtpRelayReady() bool {
	port, err := strconv.Atoi(strings.TrimSpace(os.Getenv("SMTP_RELAY_PORT")))
	host := strings.TrimSpace(os.Getenv("SMTP_RELAY_HOST"))
	username := os.Getenv("SMTP_RELAY_USERNAME")
	password := os.Getenv("SMTP_RELAY_PASSWORD")
	from := strings.TrimSpace(os.Getenv("SMTP_RELAY_FROM"))
	tlsMode := relayTLSMode()
	if err != nil || port < 1 || port > 65535 {
		return false
	}
	localMailpit := strings.EqualFold(strings.TrimSpace(os.Getenv("APP_ENVIRONMENT")), "development") &&
		host == "127.0.0.1" &&
		port == 1025 &&
		(tlsMode == "" || tlsMode == "none") &&
		username == "" &&
		password == ""
	authenticatedRelay := validRelayHostname(host) &&
		(tlsMode == "starttls_required" || tlsMode == "implicit_tls") &&
		username != "" && len(username) <= 512 &&
		password != "" && len(password) <= 512 &&
		len(username)+len(password)+2 <= 360 &&
		strings.IndexFunc(username+password, unicode.IsControl) < 0
	return strings.EqualFold(strings.TrimSpace(os.Getenv("SMTP_DELIVERY_ENABLED")), "true") &&
		(localMailpit || authenticatedRelay) &&
		validSubmissionAddress(from)
}

func relayTLSMode() string {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("SMTP_RELAY_TLS_MODE")))
	if mode != "" {
		return mode
	}
	switch strings.TrimSpace(os.Getenv("SMTP_RELAY_PORT")) {
	case "465":
		return "implicit_tls"
	case "587":
		return "starttls_required"
	default:
		return ""
	}
}

func validRelayHostname(host string) bool {
	if host == "" || len(host) > 253 || !utf8.ValidString(host) {
		return false
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 ||
			!isASCIIAlphaNumeric(label[0]) ||
			!isASCIIAlphaNumeric(label[len(label)-1]) {
			return false
		}
		for _, character := range label {
			if !(isASCIIAlphaNumeric(byte(character)) || character == '-') {
				return false
			}
		}
	}
	return true
}

func isASCIIAlphaNumeric(value byte) bool {
	return value >= 'a' && value <= 'z' ||
		value >= 'A' && value <= 'Z' ||
		value >= '0' && value <= '9'
}

var errIdempotencyConflict = errors.New("idempotency key already used with a different submission")

func (h Handler) submit(w http.ResponseWriter, r *http.Request) {
	h.submitWithResponse(w, r, false)
}

func (h Handler) sendEmail(w http.ResponseWriter, r *http.Request) {
	h.submitWithResponse(w, r, true)
}

func (h Handler) submitWithResponse(w http.ResponseWriter, r *http.Request, cleanResponse bool) {
	principal, ok := h.principal(w, r, "delivery:write")
	if !ok {
		return
	}
	idempotencyKey := r.Header.Get("Idempotency-Key")
	if !validIdempotencyKey(idempotencyKey) {
		Error(w, http.StatusBadRequest, "invalid_request", "Idempotency-Key must be 1-256 ASCII letters, numbers, or - _ . :")
		return
	}
	deliveryMode := submissionDeliveryMode()
	if deliveryMode == "" {
		Error(w, http.StatusServiceUnavailable, "delivery_unavailable", "SMTP delivery is not configured")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxSubmissionBytes+(64<<10))
	var input submissionRequest
	if err := decodeJSON(r, &input); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			Error(w, http.StatusRequestEntityTooLarge, "message_too_large", "submission request exceeds the maximum size")
			return
		}
		Error(w, http.StatusBadRequest, "invalid_request", "invalid JSON submission")
		return
	}
	submission, err := normalizeSubmission(input)
	if err != nil {
		Error(w, http.StatusBadRequest, "invalid_submission", "sender, recipients, subject, or message body is invalid")
		return
	}
	if h.Postgres == nil {
		Error(w, http.StatusServiceUnavailable, "submission_unavailable", "durable message queue is unavailable")
		return
	}
	item, created, err := h.Postgres.EnqueueSubmissionWithDelivery(
		r.Context(), principal, idempotencyKey, submission, deliveryMode,
	)
	switch {
	case errors.Is(err, errIdempotencyConflict):
		Error(w, http.StatusConflict, "idempotency_conflict", "Idempotency-Key was already used for a different submission")
		return
	case errors.Is(err, ErrForbidden):
		Error(w, http.StatusForbidden, "sender_domain_unverified", "sender address must use a verified tenant domain")
		return
	case errors.Is(err, ErrInvalid):
		Error(w, http.StatusBadRequest, "invalid_submission", "submission exceeds queue limits or contains invalid data")
		return
	case errors.Is(err, ErrSuppressed):
		Error(w, http.StatusUnprocessableEntity, "recipient_suppressed", "one or more recipients are suppressed for this tenant")
		return
	case err != nil:
		logSubmissionError(w, "message submission failed", err)
		Error(w, http.StatusServiceUnavailable, "submission_unavailable", "message could not be added to the queue")
		return
	}
	slog.Info("message submission enqueued",
		"request_id", w.Header().Get(requestIDHeader),
		"message_id", item.ID,
		"created", created,
		"recipient_count", len(item.To)+len(item.Cc)+len(item.Bcc),
	)
	if cleanResponse {
		JSON(w, http.StatusAccepted, map[string]any{
			"id":      item.ID,
			"status":  item.Status,
			"message": "Message accepted into the durable queue.",
		})
		return
	}
	JSON(w, http.StatusAccepted, map[string]any{
		"submission": item,
		"created":    created,
		"message":    "Accepted into the durable queue; delivery is not confirmed.",
	})
}

func (h Handler) submissions(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.principal(w, r, "delivery:read")
	if !ok {
		return
	}
	if h.Postgres == nil {
		Error(w, http.StatusServiceUnavailable, "submission_unavailable", "durable message queue is unavailable")
		return
	}
	limit, err := queryLimit(r)
	if err != nil {
		Error(w, http.StatusBadRequest, "invalid_query", "limit must be an integer from 1 to 100")
		return
	}
	items, err := h.Postgres.ListSubmissions(r.Context(), principal, limit)
	if err != nil {
		logSubmissionError(w, "message submission history failed", err)
		Error(w, http.StatusServiceUnavailable, "submission_unavailable", "submission history is temporarily unavailable")
		return
	}
	JSON(w, http.StatusOK, map[string]any{"items": items, "next_page": nil})
}

func logSubmissionError(w http.ResponseWriter, message string, err error) {
	var databaseError *pgconn.PgError
	if errors.As(err, &databaseError) {
		slog.Error(message,
			"request_id", w.Header().Get(requestIDHeader),
			"database_code", databaseError.Code,
		)
		return
	}
	slog.Error(message,
		"request_id", w.Header().Get(requestIDHeader),
		"error_type", fmt.Sprintf("%T", err),
	)
}
