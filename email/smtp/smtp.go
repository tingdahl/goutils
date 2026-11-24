//go:build !exclude_smtp

package smtp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/tingdahl/goutils/config"
	"github.com/tingdahl/goutils/email"
)

const (
	// ProviderName is the registered driver name for the SMTP email provider.
	ProviderName = "smtp"

	defaultSMTPPortStartTLS = 587
	defaultSMTPPortImplicit = 465
	defaultSMTPTimeout      = 30 * time.Second
)

// TLSMode configures how TLS is negotiated with the SMTP server.
type TLSMode string

const (
	// TLSStartTLS connects over plain TCP and upgrades via STARTTLS before authenticating (default, typically port 587).
	TLSStartTLS TLSMode = "starttls"
	// TLSImplicit connects directly over TLS/SMTPS (typically port 465).
	TLSImplicit TLSMode = "tls"
	// TLSNone disables TLS (intended only for local development/testing).
	TLSNone TLSMode = "none"
)

// AuthMethod configures the SMTP authentication mechanism.
type AuthMethod string

const (
	// AuthAuto selects the strongest mechanism advertised by the server (PLAIN, LOGIN, or CRAM-MD5).
	AuthAuto AuthMethod = "auto"
	// AuthPlain uses SMTP AUTH PLAIN.
	AuthPlain AuthMethod = "plain"
	// AuthLogin uses SMTP AUTH LOGIN.
	AuthLogin AuthMethod = "login"
	// AuthCRAMMD5 uses SMTP AUTH CRAM-MD5.
	AuthCRAMMD5 AuthMethod = "cram-md5"
)

func init() {
	email.RegisterDriver(ProviderName, Init)
}

// Init creates an authenticated SMTP Sender from environment/config and sets it as the default email.Sender.
func Init() error {
	sender, err := NewSender()
	if err != nil {
		return err
	}
	email.SetDefaultSender(sender)
	return nil
}

// Sender implements email.Sender using authenticated SMTP.
type Sender struct {
	host        string
	port        int
	portSet     bool
	username    string
	password    string
	tlsMode     TLSMode
	tlsModeSet  bool
	authMethod  AuthMethod
	helo        string
	overrideTo  string
	timeout     time.Duration
	tlsConfig   *tls.Config
}

// Option configures an SMTP Sender.
type Option func(*Sender)

// WithHost sets the SMTP server hostname.
func WithHost(host string) Option {
	return func(s *Sender) {
		s.host = strings.TrimSpace(host)
	}
}

// WithPort sets the SMTP server port.
func WithPort(port int) Option {
	return func(s *Sender) {
		s.port = port
		s.portSet = true
	}
}

// WithUsername sets the SMTP authentication username.
func WithUsername(username string) Option {
	return func(s *Sender) {
		s.username = strings.TrimSpace(username)
	}
}

// WithPassword sets the SMTP authentication password.
func WithPassword(password string) Option {
	return func(s *Sender) {
		s.password = password
	}
}

// WithCredentials sets both the SMTP authentication username and password.
func WithCredentials(username, password string) Option {
	return func(s *Sender) {
		s.username = strings.TrimSpace(username)
		s.password = password
	}
}

// WithTLSMode sets the TLS mode (starttls, tls, or none).
func WithTLSMode(mode TLSMode) Option {
	return func(s *Sender) {
		s.tlsMode = TLSMode(strings.ToLower(strings.TrimSpace(string(mode))))
		s.tlsModeSet = true
	}
}

// WithAuthMethod sets the SMTP AUTH mechanism (auto, plain, login, or cram-md5).
func WithAuthMethod(method AuthMethod) Option {
	return func(s *Sender) {
		s.authMethod = AuthMethod(strings.ToLower(strings.TrimSpace(string(method))))
	}
}

// WithHelo sets the optional EHLO/HELO client identity.
func WithHelo(helo string) Option {
	return func(s *Sender) {
		s.helo = strings.TrimSpace(helo)
	}
}

// WithTimeout sets the dial and send timeout.
func WithTimeout(timeout time.Duration) Option {
	return func(s *Sender) {
		if timeout > 0 {
			s.timeout = timeout
		}
	}
}

// WithTLSConfig sets a custom tls.Config (useful for custom CAs or testing).
func WithTLSConfig(cfg *tls.Config) Option {
	return func(s *Sender) {
		s.tlsConfig = cfg
	}
}

// WithOverrideTo sets an instance-level recipient override address.
// If set, this takes precedence over the global override address.
func WithOverrideTo(overrideTo string) Option {
	return func(s *Sender) {
		s.overrideTo = strings.TrimSpace(overrideTo)
	}
}

// WithConfig loads SMTP settings from the provided ConfigManager.
func WithConfig(cm *config.ConfigManager) Option {
	return func(s *Sender) {
		if cm == nil {
			return
		}
		if s.host == "" {
			s.host = strings.TrimSpace(cm.GetSMTPHost())
		}
		if !s.portSet {
			if portStr := strings.TrimSpace(cm.GetSMTPPort()); portStr != "" {
				if p, err := strconv.Atoi(portStr); err == nil {
					s.port = p
					s.portSet = true
				} else {
					// Preserve invalid port to fail validation cleanly below.
					s.port = -1
					s.portSet = true
				}
			}
		}
		if s.username == "" {
			s.username = strings.TrimSpace(cm.GetSMTPUsername())
		}
		if s.password == "" {
			s.password = cm.GetSMTPPassword()
		}
		if !s.tlsModeSet {
			if mode := strings.ToLower(strings.TrimSpace(cm.GetSMTPTLSMode())); mode != "" {
				s.tlsMode = TLSMode(mode)
				s.tlsModeSet = true
			}
		}
		if s.authMethod == "" || s.authMethod == AuthAuto {
			if method := strings.ToLower(strings.TrimSpace(cm.GetSMTPAuthMethod())); method != "" {
				s.authMethod = AuthMethod(method)
			}
		}
		if s.helo == "" {
			s.helo = strings.TrimSpace(cm.GetSMTPHelo())
		}
		if s.overrideTo == "" {
			s.overrideTo = strings.TrimSpace(cm.GetEmailOverrideTo())
		}
	}
}

// NewSender creates a new authenticated SMTP Sender initialized with the provided options.
// If options are omitted, settings are loaded from goutils/config defaults.
func NewSender(opts ...Option) (*Sender, error) {
	sender := &Sender{
		tlsMode:    TLSStartTLS,
		authMethod: AuthAuto,
		timeout:    defaultSMTPTimeout,
	}

	WithConfig(config.Config())(sender)

	for _, opt := range opts {
		if opt != nil {
			opt(sender)
		}
	}

	if sender.host == "" {
		return nil, errors.New("smtp email: host is required (set SMTP_HOST or use WithHost)")
	}
	if sender.username == "" {
		return nil, errors.New("smtp email: username is required (set SMTP_USERNAME or use WithUsername)")
	}
	if sender.password == "" {
		return nil, errors.New("smtp email: password is required (set SMTP_PASSWORD or use WithPassword)")
	}

	// Infer implicit TLS when port 465 is configured without an explicit TLS mode.
	if sender.portSet && sender.port == defaultSMTPPortImplicit && !sender.tlsModeSet {
		sender.tlsMode = TLSImplicit
	}

	switch sender.tlsMode {
	case TLSStartTLS, TLSImplicit, TLSNone:
	default:
		return nil, fmt.Errorf("smtp email: invalid TLS mode %q (must be 'starttls', 'tls', or 'none')", sender.tlsMode)
	}

	if !sender.portSet {
		if sender.tlsMode == TLSImplicit {
			sender.port = defaultSMTPPortImplicit
		} else {
			sender.port = defaultSMTPPortStartTLS
		}
	}
	if sender.port < 1 || sender.port > 65535 {
		return nil, fmt.Errorf("smtp email: invalid port %d (must be between 1 and 65535)", sender.port)
	}

	switch sender.authMethod {
	case AuthAuto, AuthPlain, AuthLogin, AuthCRAMMD5:
	default:
		return nil, fmt.Errorf("smtp email: invalid auth method %q (must be 'auto', 'plain', 'login', or 'cram-md5')", sender.authMethod)
	}

	return sender, nil
}

// Send sends an email message via authenticated SMTP.
func (s *Sender) Send(ctx context.Context, msg *email.Message) error {
	if msg == nil {
		return email.ErrNilMessage
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("smtp email: context error before send: %w", err)
	}

	override := s.overrideTo
	if override == "" {
		override = email.GetGlobalOverrideTo()
	}

	effectiveMsg := msg.ApplyOverride(override)
	if override != "" {
		slog.InfoContext(ctx, "email recipient overridden", "override_to", override, "subject", msg.Subject)
	}

	if err := effectiveMsg.Validate(); err != nil {
		return err
	}

	payload, err := buildMIMEMessage(effectiveMsg)
	if err != nil {
		return err
	}

	addr := net.JoinHostPort(s.host, strconv.Itoa(s.port))
	tlsCfg := s.effectiveTLSConfig()

	var conn net.Conn
	dialer := &net.Dialer{Timeout: s.timeout}
	if s.tlsMode == TLSImplicit {
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: tlsCfg}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp email: failed to connect to %s: %w", addr, err)
	}
	defer conn.Close()

	// Ensure context cancellation or timeout aborts blocking I/O immediately.
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else if s.timeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(s.timeout))
	}
	stopAfter := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopAfter()

	client, err := smtp.NewClient(conn, s.host)
	if err != nil {
		return fmt.Errorf("smtp email: failed to initialize SMTP client: %w", err)
	}
	defer client.Close()

	if s.helo != "" {
		if err := client.Hello(s.helo); err != nil {
			return fmt.Errorf("smtp email: HELO/EHLO failed: %w", err)
		}
	}

	if s.tlsMode == TLSStartTLS {
		ok, _ := client.Extension("STARTTLS")
		if !ok {
			return errors.New("smtp email: server does not support STARTTLS (refusing plaintext downgrade)")
		}
		if err := client.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("smtp email: STARTTLS handshake failed: %w", err)
		}
	}

	auth, err := s.selectAuth(client)
	if err != nil {
		return err
	}
	if err := client.Auth(auth); err != nil {
		return fmt.Errorf("smtp email: authentication failed: %w", err)
	}

	if err := client.Mail(effectiveMsg.From.Email); err != nil {
		return fmt.Errorf("smtp email: MAIL FROM failed: %w", err)
	}

	recipients := make([]email.Address, 0, len(effectiveMsg.To)+len(effectiveMsg.CC)+len(effectiveMsg.BCC))
	recipients = append(recipients, effectiveMsg.To...)
	recipients = append(recipients, effectiveMsg.CC...)
	recipients = append(recipients, effectiveMsg.BCC...)
	for _, rcpt := range recipients {
		if err := client.Rcpt(rcpt.Email); err != nil {
			return fmt.Errorf("smtp email: RCPT TO %q failed: %w", rcpt.Email, err)
		}
	}

	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp email: DATA command failed: %w", err)
	}
	if _, err := w.Write(payload); err != nil {
		_ = w.Close()
		return fmt.Errorf("smtp email: failed writing message payload: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp email: failed finalizing message payload: %w", err)
	}

	if err := client.Quit(); err != nil {
		return fmt.Errorf("smtp email: QUIT failed: %w", err)
	}
	return nil
}

func (s *Sender) effectiveTLSConfig() *tls.Config {
	var cfg *tls.Config
	if s.tlsConfig != nil {
		cfg = s.tlsConfig.Clone()
	} else {
		cfg = &tls.Config{}
	}
	if cfg.ServerName == "" {
		cfg.ServerName = s.host
	}
	if cfg.MinVersion == 0 {
		cfg.MinVersion = tls.VersionTLS12
	}
	return cfg
}

func (s *Sender) selectAuth(client *smtp.Client) (smtp.Auth, error) {
	switch s.authMethod {
	case AuthPlain:
		return smtp.PlainAuth("", s.username, s.password, s.host), nil
	case AuthLogin:
		return &loginAuth{username: s.username, password: s.password}, nil
	case AuthCRAMMD5:
		return smtp.CRAMMD5Auth(s.username, s.password), nil
	case AuthAuto:
		ok, ext := client.Extension("AUTH")
		if !ok {
			return nil, errors.New("smtp email: server does not advertise AUTH extension")
		}
		mechs := make(map[string]bool)
		for _, f := range strings.Fields(strings.ToUpper(ext)) {
			mechs[f] = true
		}
		switch {
		case mechs["PLAIN"]:
			return smtp.PlainAuth("", s.username, s.password, s.host), nil
		case mechs["LOGIN"]:
			return &loginAuth{username: s.username, password: s.password}, nil
		case mechs["CRAM-MD5"]:
			return smtp.CRAMMD5Auth(s.username, s.password), nil
		default:
			return nil, fmt.Errorf("smtp email: no supported AUTH mechanism advertised by server (%q)", ext)
		}
	default:
		return nil, fmt.Errorf("smtp email: unsupported auth method %q", s.authMethod)
	}
}

// loginAuth implements the SMTP AUTH LOGIN mechanism (RFC 4954 / Microsoft/Legacy SMTP).
type loginAuth struct {
	username string
	password string
}

func (a *loginAuth) Start(_ *smtp.ServerInfo) (string, []byte, error) {
	return "LOGIN", []byte{}, nil
}

func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	prompt := strings.ToLower(strings.TrimSpace(string(fromServer)))
	switch {
	case strings.Contains(prompt, "username"):
		return []byte(a.username), nil
	case strings.Contains(prompt, "password"):
		return []byte(a.password), nil
	default:
		return nil, fmt.Errorf("smtp email: unexpected AUTH LOGIN server prompt %q", string(fromServer))
	}
}
