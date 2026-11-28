package validate

import (
	"context"
	"errors"
	"net"
	"net/mail"
	"strings"
	"time"
)

// MaxEmailLength is the RFC 5321 limit on a forward path.
const MaxEmailLength = 254

const (
	invalidEmailMsg       = "enter a valid email address"
	undeliverableEmailMsg = "this email domain can't receive mail, check for typos"
)

// Email accepts only a bare ASCII address on a dotted internet domain. It is
// stricter than mail.ParseAddress, which also takes display names, comments,
// quoted local parts and single-label domains. ASCII-only also keeps the
// address safe to carry in a cookie value.
func Email(s string) string {
	if s == "" || len(s) > MaxEmailLength {
		return invalidEmailMsg
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return invalidEmailMsg
		}
	}
	addr, err := mail.ParseAddress(s)
	if err != nil || addr.Name != "" || addr.Address != s {
		return invalidEmailMsg
	}
	at := strings.LastIndexByte(s, '@')
	if at > 64 {
		return invalidEmailMsg
	}
	labels := strings.Split(s[at+1:], ".")
	if len(labels) < 2 {
		return invalidEmailMsg
	}
	for _, label := range labels {
		if !isHostLabel(label) {
			return invalidEmailMsg
		}
	}
	if tld := labels[len(labels)-1]; (len(tld) < 2 || !isLetters(tld)) && !strings.HasPrefix(strings.ToLower(tld), "xn--") {
		return invalidEmailMsg
	}
	return ""
}

func isHostLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := 0; i < len(label); i++ {
		if c := label[i]; !isLetter(c) && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func isLetters(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isLetter(s[i]) {
			return false
		}
	}
	return true
}

func isLetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// MailResolver is the part of *net.Resolver that EmailDomain needs.
type MailResolver interface {
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
	LookupHost(ctx context.Context, host string) ([]string, error)
}

// EmailDomain checks that the domain of an address that passed Email can
// receive mail: it has an MX record other than the RFC 7505 null MX, or, with
// no MX, an address record (RFC 5321 §5.1). Only a definite answer rejects;
// timeouts and resolver failures pass, so a DNS outage or an install without
// outbound DNS never locks viewers out.
func EmailDomain(ctx context.Context, r MailResolver, email string) string {
	// The trailing dot stops the resolver from trying local search domains.
	domain := email[strings.LastIndexByte(email, '@')+1:] + "."
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	mxs, err := r.LookupMX(ctx, domain)
	switch {
	case err == nil && len(mxs) == 1 && mxs[0].Host == ".":
		return undeliverableEmailMsg
	case err == nil && len(mxs) > 0:
		return ""
	case err != nil && !isNotFound(err):
		return ""
	}
	if _, err := r.LookupHost(ctx, domain); isNotFound(err) {
		return undeliverableEmailMsg
	}
	return ""
}

func isNotFound(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}
