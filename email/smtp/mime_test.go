//go:build !exclude_smtp

package smtp

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"testing"

	"github.com/tingdahl/goutils/email"
)

func TestBuildMIMEMessage_TextOnly(t *testing.T) {
	msg := &email.Message{
		From:    email.NewAddress("sender@example.com", "Sender Name"),
		To:      []email.Address{email.NewAddress("to@example.com", "Recipient")},
		CC:      []email.Address{email.NewAddress("cc@example.com", "")},
		BCC:     []email.Address{email.NewAddress("secret-bcc@example.com", "Secret")},
		ReplyTo: &email.Address{Email: "reply@example.com", Name: "Reply Desk"},
		Subject: "Faktura för åäö",
		Text:    "Hej!\nHär är din faktura för åäö.",
		Headers: map[string]string{
			"X-Custom-ID": "abc-123",
		},
	}

	raw, err := buildMIMEMessage(msg)
	if err != nil {
		t.Fatalf("buildMIMEMessage failed: %v", err)
	}

	// Verify CRLF line endings and no Bcc leakage
	rawStr := string(raw)
	if strings.Contains(rawStr, "secret-bcc@example.com") {
		t.Errorf("BCC address leaked into MIME headers/body:\n%s", rawStr)
	}
	if !strings.Contains(rawStr, "\r\n\r\n") {
		t.Errorf("expected CRLF header/body separator")
	}

	parsed, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("mail.ReadMessage failed: %v", err)
	}

	if parsed.Header.Get("MIME-Version") != "1.0" {
		t.Errorf("MIME-Version = %q, want 1.0", parsed.Header.Get("MIME-Version"))
	}
	if parsed.Header.Get("X-Custom-ID") != "abc-123" {
		t.Errorf("X-Custom-ID = %q, want abc-123", parsed.Header.Get("X-Custom-ID"))
	}
	if parsed.Header.Get("Message-ID") == "" || !strings.HasSuffix(parsed.Header.Get("Message-ID"), "@example.com>") {
		t.Errorf("unexpected Message-ID: %q", parsed.Header.Get("Message-ID"))
	}
	if parsed.Header.Get("Date") == "" {
		t.Errorf("expected non-empty Date header")
	}

	dec := new(mime.WordDecoder)
	subj, err := dec.DecodeHeader(parsed.Header.Get("Subject"))
	if err != nil {
		t.Fatalf("failed to decode Subject: %v", err)
	}
	if subj != "Faktura för åäö" {
		t.Errorf("decoded Subject = %q, want %q", subj, "Faktura för åäö")
	}

	bodyBytes, err := io.ReadAll(quotedprintable.NewReader(parsed.Body))
	if err != nil {
		t.Fatalf("failed to read quoted-printable body: %v", err)
	}
	wantBody := strings.ReplaceAll(msg.Text, "\n", "\r\n")
	if string(bodyBytes) != wantBody {
		t.Errorf("decoded body = %q, want %q", string(bodyBytes), wantBody)
	}
}

func TestBuildMIMEMessage_MultipartAlternativeAndAttachments(t *testing.T) {
	pdfBytes := []byte("%PDF-1.4 sample invoice content for base64 wrapping test 0123456789abcdef0123456789abcdef")
	msg := &email.Message{
		From:    email.NewAddress("billing@example.com", "Billing"),
		To:      []email.Address{email.NewAddress("user@example.com", "User")},
		Subject: "Invoice #42",
		Text:    "Plain text version",
		HTML:    "<html><body><p>HTML version</p></body></html>",
		Attachments: []email.Attachment{
			{
				Name:    "invoice.pdf",
				Type:    "application/pdf",
				Content: pdfBytes,
			},
			{
				Name:    "empty.txt",
				Content: nil, // should be skipped
			},
		},
	}

	raw, err := buildMIMEMessage(msg)
	if err != nil {
		t.Fatalf("buildMIMEMessage failed: %v", err)
	}

	parsed, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("mail.ReadMessage failed: %v", err)
	}

	mediaType, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("ParseMediaType failed: %v", err)
	}
	if mediaType != "multipart/mixed" {
		t.Fatalf("top-level mediaType = %q, want multipart/mixed", mediaType)
	}

	mr := multipart.NewReader(parsed.Body, params["boundary"])

	// Part 1: multipart/alternative
	part1, err := mr.NextPart()
	if err != nil {
		t.Fatalf("expected first part: %v", err)
	}
	altType, altParams, err := mime.ParseMediaType(part1.Header.Get("Content-Type"))
	if err != nil || altType != "multipart/alternative" {
		t.Fatalf("part1 Content-Type = %q, err=%v", part1.Header.Get("Content-Type"), err)
	}

	altReader := multipart.NewReader(part1, altParams["boundary"])
	tp, err := altReader.NextPart()
	if err != nil {
		t.Fatalf("expected text part: %v", err)
	}
	tpBytes, _ := io.ReadAll(quotedprintable.NewReader(tp))
	if string(tpBytes) != "Plain text version" {
		t.Errorf("text part = %q, want %q", string(tpBytes), "Plain text version")
	}

	hp, err := altReader.NextPart()
	if err != nil {
		t.Fatalf("expected html part: %v", err)
	}
	hpBytes, _ := io.ReadAll(quotedprintable.NewReader(hp))
	if string(hpBytes) != "<html><body><p>HTML version</p></body></html>" {
		t.Errorf("html part = %q", string(hpBytes))
	}

	// Part 2: attachment
	part2, err := mr.NextPart()
	if err != nil {
		t.Fatalf("expected attachment part: %v", err)
	}
	if got := part2.Header.Get("Content-Type"); got != "application/pdf" {
		t.Errorf("attachment Content-Type = %q, want application/pdf", got)
	}
	b64Bytes, _ := io.ReadAll(part2)
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(string(b64Bytes), "\r\n", ""))
	if err != nil {
		t.Fatalf("failed to decode base64 attachment: %v", err)
	}
	if !bytes.Equal(decoded, pdfBytes) {
		t.Errorf("attachment bytes mismatch: got %q, want %q", decoded, pdfBytes)
	}

	// No 3rd part (empty attachment skipped)
	if _, err := mr.NextPart(); err != io.EOF {
		t.Errorf("expected io.EOF after 2 parts, got %v", err)
	}
}

func TestBuildMIMEMessage_HeaderInjectionRejected(t *testing.T) {
	msg := &email.Message{
		From:    email.NewAddress("from@example.com", ""),
		To:      []email.Address{email.NewAddress("to@example.com", "")},
		Subject: "Test",
		Text:    "Body",
		Headers: map[string]string{
			"X-Bad": "val\r\nBcc: attacker@evil.com",
		},
	}

	if _, err := buildMIMEMessage(msg); err == nil {
		t.Fatal("expected error for CRLF in custom header value")
	}
}
