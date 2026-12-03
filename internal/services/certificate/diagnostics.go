package certificate

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

var (
	acmePrivateKeyPattern = regexp.MustCompile(`(?s)-----BEGIN [^-\r\n]*PRIVATE KEY-----.*?(?:-----END [^-\r\n]*PRIVATE KEY-----|$)`)
	acmeSecretPattern     = regexp.MustCompile(`(?i)(["']?(?:authorization|cookie|set-cookie|password|passwd|secret[_-]?(?:key|id)?|access[_-]?key(?:[_-]?(?:id|secret))?|api[_-]?key|api[_-]?token|token|signature|credential(?:[_-]?(?:one|two))?|private[_-]?key|client[_-]?secret|keyauthorization)["']?\s*[:=]\s*)(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s,;]+)`)
	acmeHeaderPattern     = regexp.MustCompile(`(?im)\b(?:authorization|cookie|set-cookie)\s*:[^\r\n]*`)
	acmeBearerPattern     = regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[A-Za-z0-9+/=_\-.]+`)
	acmeURLPattern        = regexp.MustCompile(`(?i)https?://[^\s<>"']+`)
	acmePathPattern       = regexp.MustCompile(`(?:[A-Za-z]:\\|/)[^\s<>"']+`)
)

// Never persist raw provider responses. Strip exact credentials at the provider
// boundary, before formatting nested errors or returning them through task APIs.
type redactedACMEError struct {
	cause  error
	detail string
}

func (err *redactedACMEError) Error() string { return err.detail }
func (err *redactedACMEError) Unwrap() error { return err.cause }

func redactACMEError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	return &redactedACMEError{cause: err, detail: sanitizeACMEDiagnostic(err.Error(), secrets...)}
}

func sanitizeACMEDiagnostic(value string, secrets ...string) string {
	// Replace longer values first: a token may be a prefix of a signed value.
	var encodedSecrets []string
	for _, secret := range secrets {
		if secret = strings.TrimSpace(secret); secret != "" {
			encodedSecrets = append(encodedSecrets, secret, url.QueryEscape(secret), url.PathEscape(secret),
				html.EscapeString(secret), base64.StdEncoding.EncodeToString([]byte(secret)),
				base64.RawStdEncoding.EncodeToString([]byte(secret)), base64.URLEncoding.EncodeToString([]byte(secret)),
				base64.RawURLEncoding.EncodeToString([]byte(secret)))
			if quoted, err := json.Marshal(secret); err == nil {
				encodedSecrets = append(encodedSecrets, string(quoted[1:len(quoted)-1]))
			}
		}
	}
	sort.Slice(encodedSecrets, func(i, j int) bool { return len(encodedSecrets[i]) > len(encodedSecrets[j]) })
	for _, secret := range encodedSecrets {
		value = strings.ReplaceAll(value, secret, "[REDACTED]")
	}
	value = acmePrivateKeyPattern.ReplaceAllString(value, "[REDACTED PRIVATE KEY]")
	value = acmeHeaderPattern.ReplaceAllString(value, "[REDACTED HEADER]")
	value = acmeBearerPattern.ReplaceAllString(value, "[REDACTED AUTHORIZATION]")
	value = acmeSecretPattern.ReplaceAllString(value, "${1}[REDACTED]")
	// URLs may embed account identifiers, challenge tokens and signed queries.
	// Keep only the host; domains, DNS errors and HTTP status remain in the text.
	value = acmeURLPattern.ReplaceAllStringFunc(value, func(raw string) string {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Hostname() == "" {
			return "[URL]"
		}
		return parsed.Scheme + "://" + parsed.Host + "[URL]"
	})
	// Hide filesystem paths without consuming the host of a sanitized URL.
	value = acmePathPattern.ReplaceAllStringFunc(value, func(path string) string {
		if strings.HasPrefix(path, "//") && strings.HasSuffix(path, "[URL]") {
			return path
		}
		return "[PATH]"
	})
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
	value = strings.Join(strings.Fields(value), " ")
	runes := []rune(value)
	if len(runes) > 700 {
		value = string(runes[:700]) + "…"
	}
	return value
}

func acmeFailureStage(err error) string {
	lower := strings.ToLower(err.Error())
	for _, stage := range []struct{ marker, label string }{
		{"register acme account", "account_registration"},
		{"create acme order", "order_creation"},
		{"read acme authorization", "validation_read"},
		{"publish dns challenge", "dns_publish"},
		{"wait for dns challenge propagation", "dns_propagation"},
		{"validate domain", "domain_validation"},
		{"clean up", "challenge_cleanup"},
		{"http-01 dns lookup", "http_dns_lookup"},
		{"http-01 challenge self-check", "http_self_check"},
		{"wait for acme order", "order_ready"},
		{"finalize acme order", "certificate_issuance"},
	} {
		if strings.Contains(lower, stage.marker) {
			return stage.label
		}
	}
	return "issuance"
}

func acmeFailureSummary(challengeType string, err error) string {
	return fmt.Sprintf("ACME failure stage=%s challenge=%s problem=%s",
		acmeFailureStage(err), defaultChallengeType(challengeType), sanitizeACMEDiagnostic(acmeProblemType(err)))
}

// ProblemType comes from a remote response and must not become a free-form
// log field (including through errors.As on a redacted provider error).
func safeACMEProblemType(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if marker := strings.LastIndex(value, ":"); marker >= 0 {
		value = value[marker+1:]
	}
	switch value {
	case "accountdoesnotexist", "alreadyrevoked", "badcsr", "badnonce", "badpublickey",
		"badrevocationreason", "badsignaturealgorithm", "caa", "compound", "connection", "dns",
		"externalaccountrequired", "incorrectresponse", "invalidcontact", "malformed", "ordernotready",
		"ratelimited", "rejectedidentifier", "serverinternal", "tls", "unauthorized",
		"unsupportedcontact", "unsupportedidentifier", "useractionrequired":
		return value
	default:
		return "unknown"
	}
}
