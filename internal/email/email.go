package email

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	BaseURL                    string
	Username                   string
	Password                   string
	TemplateID                 int
	CommentTemplateID          int
	ViewTemplateID             int
	ConfirmTemplateID          int
	WelcomeTemplateID          int
	OnboardingDay2TemplateID   int
	OnboardingDay7TemplateID   int
	OrgInviteTemplateID        int
	RetentionWarningTemplateID int
	Allowlist                  []string
	DeveloperEmail             string
	FromAddress                string
	FromName                   string
	TemplateDir                string

	// SMTP backend (used when Listmonk BaseURL not set).
	SMTPHost     string
	SMTPPort     int
	SMTPUsername string
	SMTPPassword string
	// SMTPTLS controls transport security: "starttls" (default) requires
	// STARTTLS; "tls" uses implicit TLS (port 465); "auto" tries STARTTLS and
	// falls back to plaintext; "none" forces plaintext.
	SMTPTLS string

	// SendmailEnabled opts the deployment into the local sendmail(8) binary
	// as a backend of last resort. Off by default — when no Listmonk/SMTP is
	// configured and this flag is false, registrations auto-verify and
	// transactional mail is dropped with a warning.
	SendmailEnabled bool
}

type Client struct {
	config            Config
	http              *http.Client
	sendmailAvailable bool
	templates         map[string]mailTemplates
}

const defaultFromAddress = "noreply@sendrec.eu"

func New(cfg Config) *Client {
	cfg.SMTPTLS = normalizeSMTPTLS(cfg.SMTPTLS)
	if cfg.SMTPPort == 0 {
		cfg.SMTPPort = 587
	}
	if cfg.FromAddress == "" {
		cfg.FromAddress = defaultFromAddress
	}
	cfg.FromName = strings.TrimSpace(cfg.FromName)
	cfg.TemplateDir = strings.TrimSpace(cfg.TemplateDir)
	c := &Client{
		config: cfg,
		http:   &http.Client{Timeout: 10 * time.Second},
	}
	if cfg.SendmailEnabled {
		if _, err := exec.LookPath("sendmail"); err == nil {
			c.sendmailAvailable = true
		} else {
			slog.Warn("EMAIL_USE_SENDMAIL=true but sendmail binary not found on PATH; treating as no backend", "error", err)
		}
	}
	c.loadTemplates()
	c.logBackend()
	return c
}

// normalizeSMTPTLS coerces the user-supplied SMTP_TLS value into one of the
// four supported modes. Anything else (typo, whitespace, unknown value) is
// rejected with a warning and replaced with the safe default `starttls`.
// This prevents typos like `start_tls` from silently causing plaintext sends.
func normalizeSMTPTLS(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return "starttls"
	}
	switch v {
	case "starttls", "tls", "auto", "none":
		return v
	default:
		slog.Warn("unrecognized SMTP_TLS value; falling back to starttls", "value", v)
		return "starttls"
	}
}

// logBackend emits a single line describing the backend that will actually be
// used at request time. Reflects the resolved state (e.g. SendmailEnabled but
// missing binary -> "none"), not just the raw env vars.
func (c *Client) logBackend() {
	switch {
	case c.config.BaseURL != "":
		slog.Info("email backend: listmonk", "url", c.config.BaseURL)
	case c.config.SMTPHost != "":
		slog.Info("email backend: smtp", "host", c.config.SMTPHost, "tls", c.config.SMTPTLS)
	case c.sendmailAvailable:
		slog.Info("email backend: sendmail")
	default:
		slog.Warn("email backend: none — new registrations will auto-verify; existing unverified users cannot log in until manually flipped via SQL: UPDATE users SET email_verified = true WHERE email_verified = false")
	}
}

type txRequest struct {
	SubscriberEmail string         `json:"subscriber_email"`
	TemplateID      int            `json:"template_id,omitempty"`
	Body            string         `json:"body,omitempty"`
	Data            map[string]any `json:"data"`
	ContentType     string         `json:"content_type"`
	subject         string         // unexported; used only for sendmail fallback
}

// DigestVideoSummary represents a single video in a digest email.
type DigestVideoSummary struct {
	Title        string `json:"title"`
	ViewCount    int    `json:"viewCount"`
	CommentCount int    `json:"commentCount"`
	WatchURL     string `json:"watchURL"`
}

type subscriberRequest struct {
	Email  string `json:"email"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

type subscriberListResponse struct {
	Data struct {
		Results []struct {
			Email string `json:"email"`
		} `json:"results"`
	} `json:"data"`
}

// ParseAllowlist parses a comma-separated string of email addresses and
// @domain entries into a slice suitable for Config.Allowlist.
func ParseAllowlist(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			result = append(result, p)
		}
	}
	return result
}

func (c *Client) isAllowed(recipientEmail string) bool {
	if c.config.DeveloperEmail != "" {
		return true
	}
	if len(c.config.Allowlist) == 0 {
		return true
	}
	lower := strings.ToLower(recipientEmail)
	for _, entry := range c.config.Allowlist {
		entryLower := strings.ToLower(entry)
		if strings.HasPrefix(entryLower, "@") {
			if strings.HasSuffix(lower, entryLower) {
				return true
			}
		} else if lower == entryLower {
			return true
		}
	}
	slog.Warn("email blocked by allowlist", "recipient", recipientEmail)
	return false
}

func (c *Client) resolveRecipient(email string) string {
	if c.config.DeveloperEmail != "" {
		return c.config.DeveloperEmail
	}
	return email
}

func (c *Client) ensureSubscriber(ctx context.Context, email, name string) {
	email = c.resolveRecipient(email)
	query := url.Values{"search": {email}, "per_page": {"100"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.config.BaseURL+"/api/subscribers?"+query.Encode(), nil)
	if err == nil {
		req.SetBasicAuth(c.config.Username, c.config.Password)
		resp, requestErr := c.http.Do(req)
		if requestErr == nil {
			var result subscriberListResponse
			var decodeErr error
			if resp.StatusCode == http.StatusOK {
				decodeErr = json.NewDecoder(resp.Body).Decode(&result)
			}
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && decodeErr == nil {
				for _, subscriber := range result.Data.Results {
					if strings.EqualFold(subscriber.Email, email) {
						return
					}
				}
			}
		}
	}

	body := subscriberRequest{Email: email, Name: name, Status: "enabled"}
	jsonBody, err := json.Marshal(body)
	if err != nil {
		return
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodPost, c.config.BaseURL+"/api/subscribers", bytes.NewReader(jsonBody))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(c.config.Username, c.config.Password)
	resp, err := c.http.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}

// HasBackend reports whether any email delivery backend is actually usable.
// When false, registration code may skip the email-confirmation flow.
// Note: SendmailEnabled alone is not enough — the binary must exist on PATH;
// otherwise messages would be silently dropped and confirmation links would
// never reach the user.
func (c *Client) HasBackend() bool {
	return c.config.BaseURL != "" || c.config.SMTPHost != "" || c.sendmailAvailable
}

func (c *Client) sendTx(ctx context.Context, body txRequest) error {
	body.SubscriberEmail = c.resolveRecipient(body.SubscriberEmail)

	// Validate at the boundary: covers SMTP, sendmail, and any future header
	// surface (e.g. a Listmonk template that interpolates Data into Subject).
	if err := validateMessageHeaders(c.config.FromAddress, c.config.FromName, body.SubscriberEmail, body.subject); err != nil {
		return err
	}

	if c.config.BaseURL == "" {
		if c.config.SMTPHost != "" {
			return c.sendViaSMTP(ctx, body.SubscriberEmail, body.subject, body.Body)
		}
		if c.sendmailAvailable {
			return c.sendViaSendmail(ctx, body.SubscriberEmail, body.subject, body.Body)
		}
		slog.Warn("no email backend configured, dropping message", "to", body.SubscriberEmail, "subject", body.subject)
		return nil
	}

	jsonBody, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal email request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.config.BaseURL+"/api/tx", bytes.NewReader(jsonBody))
	if err != nil {
		return fmt.Errorf("create email request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(c.config.Username, c.config.Password)

	resp, err := c.http.Do(req)
	if err != nil {
		if c.sendmailAvailable {
			slog.Warn("listmonk request failed, falling back to sendmail", "error", err)
			return c.sendViaSendmail(ctx, body.SubscriberEmail, body.subject, body.Body)
		}
		return fmt.Errorf("listmonk send: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		if c.sendmailAvailable {
			slog.Warn("listmonk returned error, falling back to sendmail", "status", resp.StatusCode)
			return c.sendViaSendmail(ctx, body.SubscriberEmail, body.subject, body.Body)
		}
		return fmt.Errorf("listmonk send: status %d", resp.StatusCode)
	}

	return nil
}

// fromHeader formats the RFC 5322 From header. With no display name the
// header stays the bare address, matching the previous From: line. A set
// name is formatted with mail.Address so commas are quoted and non-ASCII is
// RFC 2047-encoded. The SMTP envelope (MAIL FROM) still uses FromAddress
// alone.
func (c *Client) fromHeader() string {
	if c.config.FromName == "" {
		return c.config.FromAddress
	}
	addr := mail.Address{Name: c.config.FromName, Address: c.config.FromAddress}
	return addr.String()
}

// rejectCRLF returns an error if v contains CR or LF, which would let an
// attacker inject extra SMTP headers (e.g. Bcc:, From:) via user-controlled
// values like organization names. Header values must be a single line.
func rejectCRLF(field, v string) error {
	if strings.ContainsAny(v, "\r\n") {
		return fmt.Errorf("invalid %s header: contains CR/LF", field)
	}
	return nil
}

// validateMessageHeaders rejects any field that would expose a CRLF-injection
// vector. Body is allowed to contain newlines (it is the message payload after
// the blank-line separator). fromName is checked separately because it is
// another injection surface even though it is not the envelope sender.
func validateMessageHeaders(from, fromName, to, subject string) error {
	if err := rejectCRLF("From", from); err != nil {
		return err
	}
	if err := rejectCRLF("From name", fromName); err != nil {
		return err
	}
	if err := rejectCRLF("To", to); err != nil {
		return err
	}
	if err := rejectCRLF("Subject", subject); err != nil {
		return err
	}
	return nil
}

func (c *Client) sendViaSMTP(ctx context.Context, to, subject, htmlBody string) error {
	// SMTPTLS, SMTPPort and FromAddress are normalised at construction; trust them here.
	host := c.config.SMTPHost
	port := c.config.SMTPPort
	envelopeFrom := c.config.FromAddress
	headerFrom := c.fromHeader()
	mode := c.config.SMTPTLS

	addr := net.JoinHostPort(host, strconv.Itoa(port))

	dialer := &net.Dialer{Timeout: 10 * time.Second}

	tlsConf := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}

	var conn net.Conn
	var err error
	if mode == "tls" {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsConf)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp dial: %w", err)
	}
	defer func() { _ = conn.Close() }()

	// Bound the entire SMTP session: every read/write past this point inherits
	// this deadline so a stalled relay cannot hang the request handler.
	if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return fmt.Errorf("smtp set deadline: %w", err)
	}
	// Honor caller cancellation: closing the conn forces in-flight reads/writes
	// to return immediately.
	doneCh := make(chan struct{})
	defer close(doneCh)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-doneCh:
		}
	}()

	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return fmt.Errorf("smtp client: %w", err)
	}
	defer func() { _ = client.Quit() }()

	if mode == "starttls" || mode == "auto" {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsConf); err != nil {
				return fmt.Errorf("smtp starttls: %w", err)
			}
		} else if mode == "starttls" {
			return fmt.Errorf("smtp: server does not support STARTTLS (set SMTP_TLS=auto or none to allow plaintext)")
		}
	}

	if c.config.SMTPUsername != "" {
		auth := smtp.PlainAuth("", c.config.SMTPUsername, c.config.SMTPPassword, host)
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}

	if err := client.Mail(envelopeFrom); err != nil {
		return fmt.Errorf("smtp mail from: %w", err)
	}
	if err := client.Rcpt(to); err != nil {
		return fmt.Errorf("smtp rcpt to: %w", err)
	}
	wc, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	msg := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=UTF-8\r\n\r\n%s",
		headerFrom, to, subject, htmlBody)
	if _, err := wc.Write([]byte(msg)); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := wc.Close(); err != nil {
		return fmt.Errorf("smtp close: %w", err)
	}
	return nil
}

func (c *Client) sendViaSendmail(ctx context.Context, to, subject, htmlBody string) error {
	if _, err := exec.LookPath("sendmail"); err != nil {
		slog.Warn("sendmail not available, skipping email", "to", to, "subject", subject)
		return nil
	}

	// header CRLF rejection happens upstream in sendTx.
	msg := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=UTF-8\r\n\r\n%s",
		c.fromHeader(), to, subject, htmlBody)

	cmd := exec.CommandContext(ctx, "sendmail", "-t")
	cmd.Stdin = strings.NewReader(msg)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("sendmail: %w", err)
	}
	return nil
}

func (c *Client) SendPasswordReset(ctx context.Context, toEmail, toName, resetLink string) error {
	if !c.isAllowed(toEmail) {
		return nil
	}

	if c.config.BaseURL != "" {
		c.ensureSubscriber(ctx, toEmail, toName)
	}

	data := PasswordResetData{Name: toName, ResetLink: resetLink}
	subject, body, err := c.render(MailKindPasswordReset, data)
	if err != nil {
		return err
	}

	tx := txRequest{
		SubscriberEmail: toEmail,
		Data: map[string]any{
			"resetLink": resetLink,
			"name":      toName,
		},
		ContentType: "html",
		subject:     subject,
		Body:        body,
	}

	if c.config.TemplateID != 0 {
		tx.TemplateID = c.config.TemplateID
	}

	return c.sendTx(ctx, tx)
}

func (c *Client) SendCommentNotification(ctx context.Context, toEmail, toName, videoTitle, commentAuthor, commentBody, watchURL string) error {
	if !c.isAllowed(toEmail) {
		return nil
	}

	if c.config.BaseURL != "" {
		c.ensureSubscriber(ctx, toEmail, toName)
	}

	data := CommentNotificationData{
		Name:          toName,
		VideoTitle:    videoTitle,
		CommentAuthor: commentAuthor,
		CommentBody:   commentBody,
		WatchURL:      watchURL,
	}
	subject, body, err := c.render(MailKindCommentNotification, data)
	if err != nil {
		return err
	}

	tx := txRequest{
		SubscriberEmail: toEmail,
		Data: map[string]any{
			"name":          toName,
			"videoTitle":    videoTitle,
			"commentAuthor": commentAuthor,
			"commentBody":   commentBody,
			"watchURL":      watchURL,
		},
		ContentType: "html",
		subject:     subject,
		Body:        body,
	}

	if c.config.CommentTemplateID != 0 {
		tx.TemplateID = c.config.CommentTemplateID
	}

	return c.sendTx(ctx, tx)
}

func (c *Client) SendViewNotification(ctx context.Context, toEmail, toName, videoTitle, watchURL string, viewCount int) error {
	if !c.isAllowed(toEmail) {
		return nil
	}

	if c.config.BaseURL != "" {
		c.ensureSubscriber(ctx, toEmail, toName)
	}

	data := ViewNotificationData{
		Name:       toName,
		VideoTitle: videoTitle,
		WatchURL:   watchURL,
		ViewCount:  viewCount,
	}
	subject, body, err := c.render(MailKindViewNotification, data)
	if err != nil {
		return err
	}

	tx := txRequest{
		SubscriberEmail: toEmail,
		Data: map[string]any{
			"name":       toName,
			"videoTitle": videoTitle,
			"watchURL":   watchURL,
			"viewCount":  strconv.Itoa(viewCount),
			"isDigest":   "false",
		},
		ContentType: "html",
		subject:     subject,
		Body:        body,
	}

	if c.config.ViewTemplateID != 0 {
		tx.TemplateID = c.config.ViewTemplateID
	}

	return c.sendTx(ctx, tx)
}

func (c *Client) SendConfirmation(ctx context.Context, toEmail, toName, confirmLink string) error {
	if c.config.BaseURL != "" {
		c.ensureSubscriber(ctx, toEmail, toName)
	}

	data := EmailConfirmationData{Name: toName, ConfirmLink: confirmLink}
	subject, body, err := c.render(MailKindEmailConfirmation, data)
	if err != nil {
		return err
	}

	tx := txRequest{
		SubscriberEmail: toEmail,
		Data: map[string]any{
			"confirmLink": confirmLink,
			"name":        toName,
		},
		ContentType: "html",
		subject:     subject,
		Body:        body,
	}

	if c.config.ConfirmTemplateID != 0 {
		tx.TemplateID = c.config.ConfirmTemplateID
	}

	return c.sendTx(ctx, tx)
}

func (c *Client) SendWelcome(ctx context.Context, toEmail, toName, dashboardURL string) error {
	if c.config.BaseURL != "" {
		c.ensureSubscriber(ctx, toEmail, toName)
	}

	data := WelcomeData{Name: toName, DashboardURL: dashboardURL, GitHubURL: sendrecGitHubURL}
	subject, body, err := c.render(MailKindWelcome, data)
	if err != nil {
		return err
	}

	tx := txRequest{
		SubscriberEmail: toEmail,
		Data: map[string]any{
			"name":         toName,
			"dashboardURL": dashboardURL,
			"githubURL":    sendrecGitHubURL,
		},
		ContentType: "html",
		subject:     subject,
		Body:        body,
	}

	if c.config.WelcomeTemplateID != 0 {
		tx.TemplateID = c.config.WelcomeTemplateID
	}

	return c.sendTx(ctx, tx)
}

func (c *Client) SendOnboardingDay2(ctx context.Context, toEmail, toName, dashboardURL string) error {
	if c.config.BaseURL != "" {
		c.ensureSubscriber(ctx, toEmail, toName)
	}

	data := OnboardingDay2Data{Name: toName, DashboardURL: dashboardURL}
	subject, body, err := c.render(MailKindOnboardingDay2, data)
	if err != nil {
		return err
	}

	tx := txRequest{
		SubscriberEmail: toEmail,
		Data: map[string]any{
			"name":         toName,
			"dashboardURL": dashboardURL,
		},
		ContentType: "html",
		subject:     subject,
		Body:        body,
	}

	if c.config.OnboardingDay2TemplateID != 0 {
		tx.TemplateID = c.config.OnboardingDay2TemplateID
	}

	return c.sendTx(ctx, tx)
}

func (c *Client) SendOnboardingDay7(ctx context.Context, toEmail, toName, dashboardURL string) error {
	if c.config.BaseURL != "" {
		c.ensureSubscriber(ctx, toEmail, toName)
	}

	data := OnboardingDay7Data{Name: toName, DashboardURL: dashboardURL}
	subject, body, err := c.render(MailKindOnboardingDay7, data)
	if err != nil {
		return err
	}

	tx := txRequest{
		SubscriberEmail: toEmail,
		Data: map[string]any{
			"name":         toName,
			"dashboardURL": dashboardURL,
		},
		ContentType: "html",
		subject:     subject,
		Body:        body,
	}

	if c.config.OnboardingDay7TemplateID != 0 {
		tx.TemplateID = c.config.OnboardingDay7TemplateID
	}

	return c.sendTx(ctx, tx)
}

func (c *Client) SendDigestNotification(ctx context.Context, toEmail, toName string, videos []DigestVideoSummary) error {
	if !c.isAllowed(toEmail) {
		return nil
	}

	if c.config.BaseURL != "" {
		c.ensureSubscriber(ctx, toEmail, toName)
	}

	totalViews := 0
	totalComments := 0
	for _, v := range videos {
		totalViews += v.ViewCount
		totalComments += v.CommentCount
	}

	data := WeeklyDigestData{
		Name:          toName,
		TotalViews:    totalViews,
		TotalComments: totalComments,
		Videos:        videos,
	}
	subject, body, err := c.render(MailKindWeeklyDigest, data)
	if err != nil {
		return err
	}

	tx := txRequest{
		SubscriberEmail: toEmail,
		Data: map[string]any{
			"name":          toName,
			"isDigest":      "true",
			"totalViews":    strconv.Itoa(totalViews),
			"totalComments": strconv.Itoa(totalComments),
			"videos":        videos,
		},
		ContentType: "html",
		subject:     subject,
		Body:        body,
	}

	if c.config.ViewTemplateID != 0 {
		tx.TemplateID = c.config.ViewTemplateID
	}

	return c.sendTx(ctx, tx)
}

func (c *Client) SendOrgInvite(ctx context.Context, toEmail, orgName, inviterName, acceptLink string) error {
	if c.config.BaseURL != "" {
		c.ensureSubscriber(ctx, toEmail, "")
	}

	data := OrgInviteData{OrgName: orgName, InviterName: inviterName, AcceptLink: acceptLink}
	subject, body, err := c.render(MailKindOrgInvite, data)
	if err != nil {
		return err
	}

	tx := txRequest{
		SubscriberEmail: toEmail,
		Data: map[string]any{
			"orgName":     orgName,
			"inviterName": inviterName,
			"acceptLink":  acceptLink,
		},
		ContentType: "html",
		subject:     subject,
		Body:        body,
	}

	if c.config.OrgInviteTemplateID != 0 {
		tx.TemplateID = c.config.OrgInviteTemplateID
	}

	return c.sendTx(ctx, tx)
}

// RetentionVideoSummary represents a single video in a retention warning email.
type RetentionVideoSummary struct {
	Title    string `json:"title"`
	WatchURL string `json:"watchURL"`
}

// ErrNoEmailBackend means a message that must reach its recipient could not be
// sent because no delivery backend is configured.
var ErrNoEmailBackend = errors.New("no email backend configured")

// ErrRecipientNotAllowed reports a recipient outside EMAIL_ALLOWLIST.
var ErrRecipientNotAllowed = errors.New("recipient not in email allowlist")

// SendInvoiceEmailChanged tells the previous invoice address that receipts,
// invoices and billing-portal access moved, so a hijacked or mistaken change
// doesn't go unnoticed.
func (c *Client) SendInvoiceEmailChanged(ctx context.Context, toEmail, newEmail string) error {
	if !c.isAllowed(toEmail) {
		return nil
	}
	if c.config.BaseURL != "" {
		c.ensureSubscriber(ctx, toEmail, "")
	}

	subject, body, err := c.render(MailKindInvoiceEmailChanged, InvoiceEmailChangedData{NewEmail: newEmail})
	if err != nil {
		return err
	}

	// No Listmonk template: LISTMONK_TEMPLATE_ID is shaped for other mails, and
	// a template would replace this body.
	tx := txRequest{
		SubscriberEmail: toEmail,
		Data:            map[string]any{"newEmail": newEmail},
		ContentType:     "html",
		subject:         subject,
		Body:            body,
	}

	return c.sendTx(ctx, tx)
}

func (c *Client) SendRetentionWarning(ctx context.Context, toEmail string, videos []RetentionVideoSummary, expiryDate string) error {
	// The warning is the owner's only notice before deletion. sendTx drops
	// messages when there is no backend; this one must fail instead, so the
	// video is never recorded as warned.
	if !c.HasBackend() {
		return ErrNoEmailBackend
	}
	if c.config.BaseURL != "" {
		c.ensureSubscriber(ctx, toEmail, "")
	}

	data := RetentionWarningData{Videos: videos, ExpiryDate: expiryDate}
	subject, body, err := c.render(MailKindRetentionWarning, data)
	if err != nil {
		return err
	}

	tx := txRequest{
		SubscriberEmail: toEmail,
		Data: map[string]any{
			"videos":     videos,
			"expiryDate": expiryDate,
		},
		ContentType: "html",
		subject:     subject,
		Body:        body,
	}

	if c.config.RetentionWarningTemplateID != 0 {
		tx.TemplateID = c.config.RetentionWarningTemplateID
	}

	return c.sendTx(ctx, tx)
}

// SendViewerCode emails the one-time code an email gate asks for. Unlike the
// notification senders it fails instead of dropping the message, because the
// viewer is waiting at the gate for it.
func (c *Client) SendViewerCode(ctx context.Context, toEmail, code string) error {
	if !c.HasBackend() {
		return ErrNoEmailBackend
	}
	if !c.isAllowed(toEmail) {
		return ErrRecipientNotAllowed
	}
	// Listmonk's /api/tx only sends to existing subscribers. The viewer joins no
	// list, so this never subscribes them to anything.
	if c.config.BaseURL != "" {
		c.ensureSubscriber(ctx, toEmail, "")
	}

	subject, body, err := c.render(MailKindViewerCode, ViewerCodeData{Code: code})
	if err != nil {
		return err
	}

	// No Listmonk template: LISTMONK_TEMPLATE_ID is shaped for other mails, and
	// a template would replace this body.
	return c.sendTx(ctx, txRequest{
		SubscriberEmail: toEmail,
		Data:            map[string]any{"code": code},
		ContentType:     "html",
		subject:         subject,
		Body:            body,
	})
}
