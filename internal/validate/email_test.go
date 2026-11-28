package validate

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
)

func TestEmail(t *testing.T) {
	const bad = "enter a valid email address"
	local64 := strings.Repeat("a", 64)
	// 64 + 1 + 189 = 254 bytes
	at254 := local64 + "@" + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 57) + ".com"
	tests := []struct {
		input string
		want  string
	}{
		{"alice@example.com", ""},
		{"Alice.Smith+tag@sub.example.co.uk", ""},
		{"o'brien@example.ie", ""},
		{"a|b@example.com", ""},
		{"user@xn--mnchen-3ya.de", ""},
		{"user@example.xn--p1ai", ""},
		{"user@my-domain.io", ""},
		{local64 + "@example.com", ""},
		{at254, ""},

		{"", bad},
		{"@", bad},
		{"a@", bad},
		{"@example.com", bad},
		{"a@b", bad},
		{"test@localhost", bad},
		{"a@b.c", bad},
		{"a@b@example.com", bad},
		{"a..b@example.com", bad},
		{".a@example.com", bad},
		{"a.@example.com", bad},
		{"Alice <alice@example.com>", bad},
		{"<alice@example.com>", bad},
		{"alice@example.com (Alice)", bad},
		{`"a b"@example.com`, bad},
		{`"ab"@example.com`, bad},
		{"a;b@example.com", bad},
		{"alice@ex ample.com", bad},
		{"alice@-example.com", bad},
		{"alice@example-.com", bad},
		{"alice@exa_mple.com", bad},
		{"alice@example..com", bad},
		{"alice@example.com.", bad},
		{"alice@[192.0.2.1]", bad},
		{"alice@192.0.2.1", bad},
		{"ü@example.com", bad},
		{"user@münchen.de", bad},
		{"alice@example.c0m", bad},
		{local64 + "a@example.com", bad},
		{at254[:len(at254)-4] + "x.com", bad},
		{"alice@" + strings.Repeat("a", 64) + ".com", bad},
	}
	for _, tt := range tests {
		if got := Email(tt.input); got != tt.want {
			t.Errorf("Email(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

type fakeResolver struct {
	mx      []*net.MX
	mxErr   error
	host    []string
	hostErr error
	queried []string
}

func (f *fakeResolver) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	f.queried = append(f.queried, "MX "+name)
	return f.mx, f.mxErr
}

func (f *fakeResolver) LookupHost(_ context.Context, host string) ([]string, error) {
	f.queried = append(f.queried, "A "+host)
	return f.host, f.hostErr
}

func TestEmailDomain(t *testing.T) {
	const bad = "this email domain can't receive mail, check for typos"
	notFound := &net.DNSError{Err: "no such host", Name: "x", IsNotFound: true}
	temporary := &net.DNSError{Err: "server misbehaving", Name: "x", IsTemporary: true}
	timeout := &net.DNSError{Err: "i/o timeout", Name: "x", IsTimeout: true}

	tests := []struct {
		name string
		r    *fakeResolver
		want string
	}{
		{"has MX", &fakeResolver{mx: []*net.MX{{Host: "mx.example.org.", Pref: 10}}}, ""},
		{"null MX", &fakeResolver{mx: []*net.MX{{Host: ".", Pref: 0}}, host: []string{"192.0.2.1"}}, bad},
		{"no MX, has address", &fakeResolver{mxErr: notFound, host: []string{"192.0.2.1"}}, ""},
		{"no MX, no address", &fakeResolver{mxErr: notFound, hostErr: notFound}, bad},
		{"MX lookup fails temporarily", &fakeResolver{mxErr: temporary}, ""},
		{"MX lookup times out", &fakeResolver{mxErr: timeout}, ""},
		{"context deadline", &fakeResolver{mxErr: context.DeadlineExceeded}, ""},
		{"no MX, address lookup fails", &fakeResolver{mxErr: notFound, hostErr: temporary}, ""},
		{"unexpected error", &fakeResolver{mxErr: errors.New("dial udp: network is unreachable")}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := EmailDomain(context.Background(), tt.r, "alice@Example.com"); got != tt.want {
				t.Errorf("EmailDomain() = %q, want %q", got, tt.want)
			}
		})
	}

	t.Run("queries the absolute domain", func(t *testing.T) {
		r := &fakeResolver{mxErr: notFound, host: []string{"192.0.2.1"}}
		EmailDomain(context.Background(), r, "alice@mail.example.com")
		want := []string{"MX mail.example.com.", "A mail.example.com."}
		if strings.Join(r.queried, ",") != strings.Join(want, ",") {
			t.Errorf("queried %v, want %v", r.queried, want)
		}
	})
}
