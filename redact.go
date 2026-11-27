package main

import (
	"encoding/base64"
	"net/url"
	"sort"
	"strings"
)

const redacted = "[REDACTED]"

// redactor removes credentials, in every encoding this tool could produce,
// from free-text error details before they are printed or stored. Error
// categories are fixed strings and never pass through it.
type redactor struct{ secrets []string }

func newRedactor(username, password string) *redactor {
	if username == "" && password == "" {
		return &redactor{} // direct mode: no credentials (":" must not be redacted)
	}
	set := map[string]bool{}
	add := func(s string) {
		if s != "" {
			set[s] = true
		}
	}
	pair := username + ":" + password
	for _, s := range []string{password, username, pair} {
		add(s)
		add(url.QueryEscape(s))
		add(url.PathEscape(s))
	}
	add(url.UserPassword(username, password).String())
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		add(enc.EncodeToString([]byte(pair)))
	}
	r := &redactor{}
	for s := range set {
		r.secrets = append(r.secrets, s)
	}
	// Longest first so a composite secret is removed before its parts.
	sort.Slice(r.secrets, func(i, j int) bool { return len(r.secrets[i]) > len(r.secrets[j]) })
	return r
}

func (r *redactor) clean(s string) string {
	if r == nil {
		return s
	}
	for _, sec := range r.secrets {
		s = strings.ReplaceAll(s, sec, redacted)
	}
	return s
}
