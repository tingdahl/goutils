//go:build !exclude_smtp

package smtp

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tingdahl/goutils/config"
	"github.com/tingdahl/goutils/email"
)

type capturedSMTPTransaction struct {
	helo       string
	usedTLS    bool
	authMech   string
	username   string
	password   string
	mailFrom   string
	rcptTo     []string
	data       string
}

type mockSMTPServer struct {
	listener       net.Listener
	port           int
	tlsConfig      *tls.Config
	implicitTLS    bool
	disableStartLS bool
	authMechs      string
	expectedUser   string
	expectedPass   string
	rejectRcpt     string
	delayOnMail    time.Duration

	mu           sync.Mutex
	transactions []capturedSMTPTransaction
}

func generateTestTLSConfig(t *testing.T) (*tls.Config, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("failed to create cert: %v", err)
	}
	cert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}
	parsedCert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("failed to parse cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsedCert)

	serverTLS := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}
	return serverTLS, pool
}

func startMockSMTPServer(t *testing.T, implicitTLS bool, configure func(*mockSMTPServer)) (*mockSMTPServer, *tls.Config) {
	t.Helper()
	serverTLS, pool := generateTestTLSConfig(t)

	var ln net.Listener
	var err error
	if implicitTLS {
		ln, err = tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	} else {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}

	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)

	srv := &mockSMTPServer{
		listener:     ln,
		port:         port,
		tlsConfig:    serverTLS,
		implicitTLS:  implicitTLS,
		authMechs:    "PLAIN LOGIN CRAM-MD5",
		expectedUser: "smtp-user",
		expectedPass: "smtp-pass",
	}
	if configure != nil {
		configure(srv)
	}

	go srv.serve()
	t.Cleanup(func() {
		_ = ln.Close()
	})

	clientTLS := &tls.Config{
		RootCAs:    pool,
		ServerName: "127.0.0.1",
		MinVersion: tls.VersionTLS12,
	}
	return srv, clientTLS
}

func (s *mockSMTPServer) serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func (s *mockSMTPServer) handleConn(conn net.Conn) {
	defer conn.Close()
	tx := capturedSMTPTransaction{usedTLS: s.implicitTLS}
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)

	writeLine := func(line string) {
		_, _ = w.WriteString(line + "\r\n")
		_ = w.Flush()
	}

	writeLine("220 127.0.0.1 ESMTP MockServer")

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(line)

		switch {
		case strings.HasPrefix(upper, "EHLO "):
			tx.helo = strings.TrimSpace(line[5:])
			writeLine("250-127.0.0.1 Hello " + tx.helo)
			if !tx.usedTLS && !s.disableStartLS {
				writeLine("250-STARTTLS")
			}
			writeLine("250 AUTH " + s.authMechs)

		case strings.HasPrefix(upper, "HELO "):
			tx.helo = strings.TrimSpace(line[5:])
			writeLine("250 127.0.0.1 Hello " + tx.helo)

		case upper == "STARTTLS":
			if s.disableStartLS {
				writeLine("502 Command not implemented")
				continue
			}
			writeLine("220 Ready to start TLS")
			tlsConn := tls.Server(conn, s.tlsConfig)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			r = bufio.NewReader(conn)
			w = bufio.NewWriter(conn)
			tx.usedTLS = true

		case strings.HasPrefix(upper, "AUTH "):
			parts := strings.SplitN(line[5:], " ", 2)
			mech := strings.ToUpper(strings.TrimSpace(parts[0]))
			tx.authMech = mech

			switch mech {
			case "PLAIN":
				var b64 string
				if len(parts) == 2 {
					b64 = strings.TrimSpace(parts[1])
				} else {
					writeLine("334 ")
					resp, err := r.ReadString('\n')
					if err != nil {
						return
					}
					b64 = strings.TrimSpace(resp)
				}
				decoded, err := base64.StdEncoding.DecodeString(b64)
				if err != nil {
					writeLine("535 Invalid base64")
					continue
				}
				fields := strings.Split(string(decoded), "\x00")
				if len(fields) != 3 {
					writeLine("535 Invalid PLAIN payload")
					continue
				}
				tx.username = fields[1]
				tx.password = fields[2]
				if tx.username == s.expectedUser && tx.password == s.expectedPass {
					writeLine("235 2.7.0 Authentication successful")
				} else {
					writeLine("535 5.7.8 Authentication credentials invalid")
				}

			case "LOGIN":
				writeLine("334 " + base64.StdEncoding.EncodeToString([]byte("Username:")))
				uLine, err := r.ReadString('\n')
				if err != nil {
					return
				}
				uBytes, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(uLine))
				tx.username = string(uBytes)

				writeLine("334 " + base64.StdEncoding.EncodeToString([]byte("Password:")))
				pLine, err := r.ReadString('\n')
				if err != nil {
					return
				}
				pBytes, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(pLine))
				tx.password = string(pBytes)

				if tx.username == s.expectedUser && tx.password == s.expectedPass {
					writeLine("235 2.7.0 Authentication successful")
				} else {
					writeLine("535 5.7.8 Authentication credentials invalid")
				}

			case "CRAM-MD5":
				challenge := "<12345.67890@127.0.0.1>"
				writeLine("334 " + base64.StdEncoding.EncodeToString([]byte(challenge)))
				respLine, err := r.ReadString('\n')
				if err != nil {
					return
				}
				decoded, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(respLine))
				fields := strings.SplitN(string(decoded), " ", 2)
				if len(fields) != 2 {
					writeLine("535 Invalid CRAM-MD5 response")
					continue
				}
				tx.username = fields[0]
				mac := hmac.New(md5.New, []byte(s.expectedPass))
				mac.Write([]byte(challenge))
				expectedDigest := hex.EncodeToString(mac.Sum(nil))
				if tx.username == s.expectedUser && fields[1] == expectedDigest {
					tx.password = s.expectedPass
					writeLine("235 2.7.0 Authentication successful")
				} else {
					writeLine("535 5.7.8 Authentication credentials invalid")
				}

			default:
				writeLine("504 Unrecognized authentication type")
			}

		case strings.HasPrefix(upper, "MAIL FROM:"):
			if s.delayOnMail > 0 {
				time.Sleep(s.delayOnMail)
			}
			addr := strings.TrimSpace(line[10:])
			addr = strings.TrimPrefix(addr, "<")
			addr = strings.TrimSuffix(addr, ">")
			tx.mailFrom = addr
			writeLine("250 2.1.0 Ok")

		case strings.HasPrefix(upper, "RCPT TO:"):
			addr := strings.TrimSpace(line[8:])
			addr = strings.TrimPrefix(addr, "<")
			addr = strings.TrimSuffix(addr, ">")
			if s.rejectRcpt != "" && addr == s.rejectRcpt {
				writeLine("550 5.1.1 User unknown")
				continue
			}
			tx.rcptTo = append(tx.rcptTo, addr)
			writeLine("250 2.1.5 Ok")

		case upper == "DATA":
			writeLine("354 End data with <CR><LF>.<CR><LF>")
			var dataBuf strings.Builder
			for {
				dataLine, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if dataLine == ".\r\n" || dataLine == ".\n" {
					break
				}
				if strings.HasPrefix(dataLine, "..") {
					dataLine = dataLine[1:]
				}
				dataBuf.WriteString(dataLine)
			}
			tx.data = dataBuf.String()
			writeLine("250 2.0.0 Ok: queued")

		case upper == "QUIT":
			writeLine("221 2.0.0 Bye")
			s.mu.Lock()
			s.transactions = append(s.transactions, tx)
			s.mu.Unlock()
			return

		default:
			writeLine("500 Unknown command")
		}
	}
}

func (s *mockSMTPServer) lastTx() (capturedSMTPTransaction, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.transactions) == 0 {
		return capturedSMTPTransaction{}, false
	}
	return s.transactions[len(s.transactions)-1], true
}

func TestNewSender_ValidationAndConfig(t *testing.T) {
	if _, err := NewSender(WithHost(""), WithUsername("u"), WithPassword("p")); err == nil {
		t.Error("expected error for missing host")
	}
	if _, err := NewSender(WithHost("smtp.example.com"), WithUsername(""), WithPassword("p")); err == nil {
		t.Error("expected error for missing username")
	}
	if _, err := NewSender(WithHost("smtp.example.com"), WithUsername("u"), WithPassword("")); err == nil {
		t.Error("expected error for missing password")
	}
	if _, err := NewSender(WithHost("smtp.example.com"), WithUsername("u"), WithPassword("p"), WithPort(70000)); err == nil {
		t.Error("expected error for out-of-range port")
	}
	if _, err := NewSender(WithHost("smtp.example.com"), WithUsername("u"), WithPassword("p"), WithTLSMode("invalid")); err == nil {
		t.Error("expected error for invalid TLS mode")
	}
	if _, err := NewSender(WithHost("smtp.example.com"), WithUsername("u"), WithPassword("p"), WithAuthMethod("invalid")); err == nil {
		t.Error("expected error for invalid auth method")
	}

	// Port 465 infers TLSImplicit when TLS mode is not explicitly set
	s465, err := NewSender(WithHost("smtp.example.com"), WithUsername("u"), WithPassword("p"), WithPort(465))
	if err != nil {
		t.Fatalf("NewSender(465) failed: %v", err)
	}
	if s465.tlsMode != TLSImplicit || s465.port != 465 {
		t.Errorf("expected TLSImplicit/465, got %s/%d", s465.tlsMode, s465.port)
	}

	// TLSImplicit infers port 465 when port is not explicitly set
	sTLS, err := NewSender(WithHost("smtp.example.com"), WithUsername("u"), WithPassword("p"), WithTLSMode(TLSImplicit))
	if err != nil {
		t.Fatalf("NewSender(TLSImplicit) failed: %v", err)
	}
	if sTLS.port != 465 {
		t.Errorf("expected default port 465 for TLSImplicit, got %d", sTLS.port)
	}

	// ConfigManager loading
	cm := config.NewConfigManager(func(k string) string {
		switch k {
		case config.EnvSMTPHost:
			return "smtp.tem.scw.cloud"
		case config.EnvSMTPPort:
			return "587"
		case config.EnvSMTPUsername:
			return "proj-123"
		case config.EnvSMTPPassword:
			return "sec-456"
		case config.EnvSMTPTLSMode:
			return "starttls"
		case config.EnvSMTPAuthMethod:
			return "login"
		case config.EnvSMTPHelo:
			return "mail.kvittoburken.se"
		case config.EnvEmailOverrideTo:
			return "dev@kvittoburken.se"
		default:
			return ""
		}
	})
	sCM, err := NewSender(WithConfig(cm))
	if err != nil {
		t.Fatalf("NewSender(WithConfig) failed: %v", err)
	}
	if sCM.host != "smtp.tem.scw.cloud" || sCM.port != 587 || sCM.username != "proj-123" ||
		sCM.password != "sec-456" || sCM.tlsMode != TLSStartTLS || sCM.authMethod != AuthLogin ||
		sCM.helo != "mail.kvittoburken.se" || sCM.overrideTo != "dev@kvittoburken.se" {
		t.Errorf("ConfigManager settings not applied properly: %+v", sCM)
	}
}

func TestSMTPSender_Send_StartTLS_Plain(t *testing.T) {
	srv, clientTLS := startMockSMTPServer(t, false, nil)

	sender, err := NewSender(
		WithHost("127.0.0.1"),
		WithPort(srv.port),
		WithCredentials("smtp-user", "smtp-pass"),
		WithTLSMode(TLSStartTLS),
		WithTLSConfig(clientTLS),
		WithHelo("kvittoburken.test"),
	)
	if err != nil {
		t.Fatalf("NewSender failed: %v", err)
	}

	msg := &email.Message{
		From:    email.NewAddress("noreply@kvittoburken.se", "Kvittoburken"),
		To:      []email.Address{email.NewAddress("to@example.com", "Alice")},
		CC:      []email.Address{email.NewAddress("cc@example.com", "Bob")},
		BCC:     []email.Address{email.NewAddress("bcc@example.com", "Eve")},
		Subject: "Test STARTTLS",
		Text:    "Hello via STARTTLS",
	}

	if err := sender.Send(context.Background(), msg); err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	tx, ok := srv.lastTx()
	if !ok {
		t.Fatal("expected captured SMTP transaction")
	}
	if !tx.usedTLS {
		t.Error("expected STARTTLS to upgrade connection to TLS")
	}
	if tx.authMech != "PLAIN" {
		t.Errorf("authMech = %q, want PLAIN", tx.authMech)
	}
	if tx.helo != "kvittoburken.test" {
		t.Errorf("helo = %q, want kvittoburken.test", tx.helo)
	}
	if tx.mailFrom != "noreply@kvittoburken.se" {
		t.Errorf("mailFrom = %q, want noreply@kvittoburken.se", tx.mailFrom)
	}
	if len(tx.rcptTo) != 3 {
		t.Fatalf("expected 3 RCPT TO recipients (To+CC+BCC), got %v", tx.rcptTo)
	}
	if strings.Contains(tx.data, "bcc@example.com") {
		t.Error("BCC address must not appear in DATA headers")
	}
}

func TestSMTPSender_Send_ImplicitTLS_Login(t *testing.T) {
	srv, clientTLS := startMockSMTPServer(t, true, func(s *mockSMTPServer) {
		s.authMechs = "LOGIN"
	})

	sender, err := NewSender(
		WithHost("127.0.0.1"),
		WithPort(srv.port),
		WithCredentials("smtp-user", "smtp-pass"),
		WithTLSMode(TLSImplicit),
		WithTLSConfig(clientTLS),
	)
	if err != nil {
		t.Fatalf("NewSender failed: %v", err)
	}

	msg := &email.Message{
		From:    email.NewAddress("noreply@example.com", ""),
		To:      []email.Address{email.NewAddress("user@example.com", "")},
		Subject: "Implicit TLS",
		HTML:    "<p>Implicit TLS works</p>",
	}

	if err := sender.Send(context.Background(), msg); err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	tx, ok := srv.lastTx()
	if !ok {
		t.Fatal("expected captured SMTP transaction")
	}
	if !tx.usedTLS || tx.authMech != "LOGIN" {
		t.Errorf("expected TLS + LOGIN, got usedTLS=%v, authMech=%q", tx.usedTLS, tx.authMech)
	}
}

func TestSMTPSender_Send_CRAMMD5(t *testing.T) {
	srv, clientTLS := startMockSMTPServer(t, false, func(s *mockSMTPServer) {
		s.authMechs = "CRAM-MD5"
	})

	sender, err := NewSender(
		WithHost("127.0.0.1"),
		WithPort(srv.port),
		WithCredentials("smtp-user", "smtp-pass"),
		WithTLSMode(TLSStartTLS),
		WithTLSConfig(clientTLS),
	)
	if err != nil {
		t.Fatalf("NewSender failed: %v", err)
	}

	msg := &email.Message{
		From:    email.NewAddress("noreply@example.com", ""),
		To:      []email.Address{email.NewAddress("user@example.com", "")},
		Subject: "CRAM-MD5",
		Text:    "Hello CRAM-MD5",
	}

	if err := sender.Send(context.Background(), msg); err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	tx, ok := srv.lastTx()
	if !ok || tx.authMech != "CRAM-MD5" {
		t.Fatalf("expected CRAM-MD5 auth, got ok=%v, mech=%q", ok, tx.authMech)
	}
}

func TestSMTPSender_Send_Override(t *testing.T) {
	email.ResetGlobalOverrideTo()
	defer email.ResetGlobalOverrideTo()

	srv, clientTLS := startMockSMTPServer(t, false, nil)

	email.SetGlobalOverrideTo("global-trap@example.com")

	sender, err := NewSender(
		WithHost("127.0.0.1"),
		WithPort(srv.port),
		WithCredentials("smtp-user", "smtp-pass"),
		WithTLSMode(TLSStartTLS),
		WithTLSConfig(clientTLS),
	)
	if err != nil {
		t.Fatalf("NewSender failed: %v", err)
	}

	msg := &email.Message{
		From:    email.NewAddress("noreply@example.com", ""),
		To:      []email.Address{email.NewAddress("real@example.com", "")},
		CC:      []email.Address{email.NewAddress("cc@example.com", "")},
		BCC:     []email.Address{email.NewAddress("bcc@example.com", "")},
		Subject: "Alert",
		Text:    "Body",
	}

	if err := sender.Send(context.Background(), msg); err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	tx, _ := srv.lastTx()
	if len(tx.rcptTo) != 1 || tx.rcptTo[0] != "global-trap@example.com" {
		t.Errorf("expected single override RCPT TO global-trap@example.com, got %v", tx.rcptTo)
	}

	// Instance override takes precedence
	senderInst, err := NewSender(
		WithHost("127.0.0.1"),
		WithPort(srv.port),
		WithCredentials("smtp-user", "smtp-pass"),
		WithTLSMode(TLSStartTLS),
		WithTLSConfig(clientTLS),
		WithOverrideTo("instance-trap@example.com"),
	)
	if err != nil {
		t.Fatalf("NewSender failed: %v", err)
	}
	if err := senderInst.Send(context.Background(), msg); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	tx2, _ := srv.lastTx()
	if len(tx2.rcptTo) != 1 || tx2.rcptTo[0] != "instance-trap@example.com" {
		t.Errorf("expected instance override RCPT TO, got %v", tx2.rcptTo)
	}
}

func TestSMTPSender_Errors(t *testing.T) {
	// 1. Nil message
	s, _ := NewSender(WithHost("127.0.0.1"), WithPort(587), WithCredentials("u", "p"))
	if err := s.Send(context.Background(), nil); !errors.Is(err, email.ErrNilMessage) {
		t.Errorf("expected ErrNilMessage, got %v", err)
	}

	validMsg := &email.Message{
		From:    email.NewAddress("from@example.com", ""),
		To:      []email.Address{email.NewAddress("to@example.com", "")},
		Subject: "Test",
		Text:    "Body",
	}

	// 2. STARTTLS not advertised -> refuse plaintext downgrade
	srvNoTLS, clientTLS := startMockSMTPServer(t, false, func(s *mockSMTPServer) {
		s.disableStartLS = true
	})
	sNoTLS, _ := NewSender(
		WithHost("127.0.0.1"),
		WithPort(srvNoTLS.port),
		WithCredentials("smtp-user", "smtp-pass"),
		WithTLSMode(TLSStartTLS),
		WithTLSConfig(clientTLS),
	)
	if err := sNoTLS.Send(context.Background(), validMsg); err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Errorf("expected STARTTLS refusal error, got %v", err)
	}

	// 3. Invalid credentials -> 535 auth failure
	srvAuthFail, clientTLS2 := startMockSMTPServer(t, false, nil)
	sBadAuth, _ := NewSender(
		WithHost("127.0.0.1"),
		WithPort(srvAuthFail.port),
		WithCredentials("smtp-user", "wrong-pass"),
		WithTLSMode(TLSStartTLS),
		WithTLSConfig(clientTLS2),
	)
	if err := sBadAuth.Send(context.Background(), validMsg); err == nil || !strings.Contains(err.Error(), "authentication failed") {
		t.Errorf("expected authentication failed error, got %v", err)
	}

	// 4. Rejected recipient -> 550 error
	srvRcptFail, clientTLS3 := startMockSMTPServer(t, false, func(s *mockSMTPServer) {
		s.rejectRcpt = "to@example.com"
	})
	sBadRcpt, _ := NewSender(
		WithHost("127.0.0.1"),
		WithPort(srvRcptFail.port),
		WithCredentials("smtp-user", "smtp-pass"),
		WithTLSMode(TLSStartTLS),
		WithTLSConfig(clientTLS3),
	)
	if err := sBadRcpt.Send(context.Background(), validMsg); err == nil || !strings.Contains(err.Error(), "RCPT TO") {
		t.Errorf("expected RCPT TO error, got %v", err)
	}

	// 5. Context cancellation
	srvSlow, clientTLS4 := startMockSMTPServer(t, false, func(s *mockSMTPServer) {
		s.delayOnMail = 500 * time.Millisecond
	})
	sSlow, _ := NewSender(
		WithHost("127.0.0.1"),
		WithPort(srvSlow.port),
		WithCredentials("smtp-user", "smtp-pass"),
		WithTLSMode(TLSStartTLS),
		WithTLSConfig(clientTLS4),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := sSlow.Send(ctx, validMsg); err == nil {
		t.Error("expected timeout/cancellation error on slow server, got nil")
	}
}

func TestInitAndDefaultSender_SMTP(t *testing.T) {
	email.SetDefaultSender(nil)
	defer email.SetDefaultSender(nil)

	t.Setenv(config.EnvEmailProvider, ProviderName)
	t.Setenv(config.EnvSMTPHost, "smtp.tem.scw.cloud")
	t.Setenv(config.EnvSMTPPort, "587")
	t.Setenv(config.EnvSMTPUsername, "proj-123")
	t.Setenv(config.EnvSMTPPassword, "secret-123")

	s, err := email.DefaultSender()
	if err != nil {
		t.Fatalf("DefaultSender() failed: %v", err)
	}
	if _, ok := s.(*Sender); !ok {
		t.Errorf("expected *smtp.Sender, got %T", s)
	}
}
