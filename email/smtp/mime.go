//go:build !exclude_smtp

package smtp

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/textproto"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tingdahl/goutils/email"
)

const base64LineWidth = 76

var reservedHeaders = map[string]bool{
	"from":                      true,
	"to":                        true,
	"cc":                        true,
	"bcc":                       true,
	"subject":                   true,
	"mime-version":              true,
	"content-type":              true,
	"content-transfer-encoding": true,
}

func validateHeaderValue(key, val string) error {
	if strings.TrimSpace(key) == "" {
		return fmt.Errorf("smtp email: custom header key cannot be empty")
	}
	if strings.ContainsAny(key, "\r\n:") {
		return fmt.Errorf("smtp email: invalid characters in header key %q", key)
	}
	if strings.ContainsAny(val, "\r\n") {
		return fmt.Errorf("smtp email: invalid CR/LF characters in header %q", key)
	}
	return nil
}

func formatAddressList(addrs []email.Address) string {
	parts := make([]string, len(addrs))
	for i, a := range addrs {
		parts[i] = a.String()
	}
	return strings.Join(parts, ", ")
}

func extractDomain(addr string) string {
	if idx := strings.LastIndex(addr, "@"); idx != -1 && idx+1 < len(addr) {
		return addr[idx+1:]
	}
	return "localhost"
}

func writeHeader(buf *bytes.Buffer, key, value string) {
	buf.WriteString(key)
	buf.WriteString(": ")
	buf.WriteString(value)
	buf.WriteString("\r\n")
}

func writeQuotedPrintableBody(w io.Writer, body string) error {
	qp := quotedprintable.NewWriter(w)
	if _, err := io.WriteString(qp, body); err != nil {
		return err
	}
	return qp.Close()
}

func writeBase64Body(w io.Writer, data []byte) error {
	encoded := base64.StdEncoding.EncodeToString(data)
	for i := 0; i < len(encoded); i += base64LineWidth {
		end := i + base64LineWidth
		if end > len(encoded) {
			end = len(encoded)
		}
		if _, err := io.WriteString(w, encoded[i:end]+"\r\n"); err != nil {
			return err
		}
	}
	return nil
}

func writeBodyContent(w io.Writer, textBody, htmlBody string) error {
	hasText := strings.TrimSpace(textBody) != ""
	hasHTML := strings.TrimSpace(htmlBody) != ""

	switch {
	case hasText && hasHTML:
		altWriter := multipart.NewWriter(w)
		ct := fmt.Sprintf("multipart/alternative; boundary=%q", altWriter.Boundary())
		if _, err := fmt.Fprintf(w, "Content-Type: %s\r\n\r\n", ct); err != nil {
			return err
		}

		textPart, err := altWriter.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {"text/plain; charset=utf-8"},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return err
		}
		if err := writeQuotedPrintableBody(textPart, textBody); err != nil {
			return err
		}

		htmlPart, err := altWriter.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {"text/html; charset=utf-8"},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return err
		}
		if err := writeQuotedPrintableBody(htmlPart, htmlBody); err != nil {
			return err
		}

		return altWriter.Close()

	case hasText:
		if _, err := io.WriteString(w, "Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n"); err != nil {
			return err
		}
		return writeQuotedPrintableBody(w, textBody)

	default:
		if _, err := io.WriteString(w, "Content-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n"); err != nil {
			return err
		}
		return writeQuotedPrintableBody(w, htmlBody)
	}
}

func buildMIMEMessage(msg *email.Message) ([]byte, error) {
	var buf bytes.Buffer

	writeHeader(&buf, "From", msg.From.String())
	writeHeader(&buf, "To", formatAddressList(msg.To))
	if len(msg.CC) > 0 {
		writeHeader(&buf, "Cc", formatAddressList(msg.CC))
	}
	// Note: Bcc is intentionally omitted from MIME headers; it is delivered via SMTP RCPT TO envelope only.

	if msg.ReplyTo != nil {
		writeHeader(&buf, "Reply-To", msg.ReplyTo.String())
	}

	writeHeader(&buf, "Subject", mime.QEncoding.Encode("utf-8", msg.Subject))

	hasDate := false
	hasMessageID := false
	if len(msg.Headers) > 0 {
		keys := make([]string, 0, len(msg.Headers))
		for k := range msg.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		for _, k := range keys {
			v := msg.Headers[k]
			if err := validateHeaderValue(k, v); err != nil {
				return nil, err
			}
			lower := strings.ToLower(strings.TrimSpace(k))
			if reservedHeaders[lower] {
				continue
			}
			if lower == "reply-to" && msg.ReplyTo != nil {
				continue
			}
			if lower == "date" {
				hasDate = true
			}
			if lower == "message-id" {
				hasMessageID = true
			}
			writeHeader(&buf, k, v)
		}
	}

	if !hasDate {
		writeHeader(&buf, "Date", time.Now().UTC().Format(time.RFC1123Z))
	}
	if !hasMessageID {
		writeHeader(&buf, "Message-ID", fmt.Sprintf("<%s@%s>", uuid.NewString(), extractDomain(msg.From.Email)))
	}
	writeHeader(&buf, "MIME-Version", "1.0")

	var attachments []email.Attachment
	for _, att := range msg.Attachments {
		if len(att.Content) > 0 {
			attachments = append(attachments, att)
		}
	}

	if len(attachments) == 0 {
		if err := writeBodyContent(&buf, msg.Text, msg.HTML); err != nil {
			return nil, fmt.Errorf("smtp email: failed to write message body: %w", err)
		}
		return buf.Bytes(), nil
	}

	mixedWriter := multipart.NewWriter(&buf)
	writeHeader(&buf, "Content-Type", fmt.Sprintf("multipart/mixed; boundary=%q", mixedWriter.Boundary()))
	buf.WriteString("\r\n")

	// First part: body (text, html, or multipart/alternative)
	hasText := strings.TrimSpace(msg.Text) != ""
	hasHTML := strings.TrimSpace(msg.HTML) != ""
	if hasText && hasHTML {
		var altBuf bytes.Buffer
		altWriter := multipart.NewWriter(&altBuf)

		textPart, err := altWriter.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {"text/plain; charset=utf-8"},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return nil, err
		}
		if err := writeQuotedPrintableBody(textPart, msg.Text); err != nil {
			return nil, err
		}

		htmlPart, err := altWriter.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {"text/html; charset=utf-8"},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return nil, err
		}
		if err := writeQuotedPrintableBody(htmlPart, msg.HTML); err != nil {
			return nil, err
		}
		if err := altWriter.Close(); err != nil {
			return nil, err
		}

		bodyPart, err := mixedWriter.CreatePart(textproto.MIMEHeader{
			"Content-Type": {fmt.Sprintf("multipart/alternative; boundary=%q", altWriter.Boundary())},
		})
		if err != nil {
			return nil, err
		}
		if _, err := bodyPart.Write(altBuf.Bytes()); err != nil {
			return nil, err
		}
	} else {
		ct := "text/plain; charset=utf-8"
		body := msg.Text
		if !hasText {
			ct = "text/html; charset=utf-8"
			body = msg.HTML
		}
		bodyPart, err := mixedWriter.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {ct},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return nil, err
		}
		if err := writeQuotedPrintableBody(bodyPart, body); err != nil {
			return nil, err
		}
	}

	// Subsequent parts: attachments
	for _, att := range attachments {
		name := strings.TrimSpace(att.Name)
		if name == "" {
			name = "attachment"
		}
		disp := mime.FormatMediaType("attachment", map[string]string{"filename": name})
		if disp == "" {
			disp = "attachment"
		}
		attPart, err := mixedWriter.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {att.ContentType()},
			"Content-Transfer-Encoding": {"base64"},
			"Content-Disposition":       {disp},
		})
		if err != nil {
			return nil, err
		}
		if err := writeBase64Body(attPart, att.Content); err != nil {
			return nil, err
		}
	}

	if err := mixedWriter.Close(); err != nil {
		return nil, fmt.Errorf("smtp email: failed to finalize multipart message: %w", err)
	}

	return buf.Bytes(), nil
}
