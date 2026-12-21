package upstate

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	filtered        = "[FILTERED]"
	maxMessageBytes = 1024
	maxClassBytes   = 200
	maxPathBytes    = 200
)

var defaultFilterKeys = []string{
	"password", "passwd", "pwd", "secret", "token", "api_key", "apikey", "api-key", "access_key",
	"private_key", "signing_key", "encryption_key", "auth", "authorization", "bearer", "credential",
	"cookie", "session", "csrf", "otp", "pin", "ssn", "cvv", "cvc", "card_number", "cardnumber",
	"credit_card", "iban", "routing_number", "account_number",
}

var (
	bearerRe    = regexp.MustCompile(`(?i)\b(Bearer|Basic|Token)(\s+)([A-Za-z0-9\-._~+/]{6,}=*)`)
	credLikeRe  = regexp.MustCompile(`\d|=|[a-z].*[A-Z]|[A-Z].*[a-z]`)
	camelRe     = regexp.MustCompile(`^(?:[A-Z][a-z]+)+$`)
	urlCredsRe  = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.\-]*://)[^\s/@:]*:[^\s/@]+@`)
	jwtRe       = regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{5,}\.[A-Za-z0-9_\-]{5,}(?:\.[A-Za-z0-9_\-]*)?`)
	prefixedRe  = regexp.MustCompile(`\b(?:(?:sk|pk|rk|whsec)_(?:live|test)?_?[A-Za-z0-9]{8,}|AKIA[0-9A-Z]{12,}|gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{20,}|xox[abprs]-[A-Za-z0-9\-]{8,}|glpat-[A-Za-z0-9_\-]{12,}|SG\.[A-Za-z0-9_\-]{10,})`)
	emailRe     = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	cardRe      = regexp.MustCompile(`(?:\d[ \-]?){12,18}\d`)
	longRunRe   = regexp.MustCompile(`[A-Za-z0-9+/_\-]{20,}={0,2}`)
	digitRe     = regexp.MustCompile(`\d`)
	lowerRe     = regexp.MustCompile(`[a-z]`)
	upperRe     = regexp.MustCompile(`[A-Z]`)
	deepEscaped = regexp.MustCompile(`^\\{2,}"`)
)

// scrubber masks secrets in text before anything is queued. It never raises.
type scrubber struct {
	keyed *regexp.Regexp
	pg    *regexp.Regexp
}

func newScrubber(extra []string) *scrubber {
	seen := map[string]bool{}
	var keys []string
	for _, k := range append(append([]string{}, defaultFilterKeys...), extra...) {
		k = strings.ToLower(strings.TrimSpace(k))
		if k != "" && !seen[k] {
			seen[k] = true
			keys = append(keys, regexp.QuoteMeta(k))
		}
	}
	alt := strings.Join(keys, "|")
	return &scrubber{
		keyed: regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_])(\\*["']?[\w.\-\[\]]*(?:` + alt + `)[\w.\-\[\]]*(?:\\*["'])?)(\s*(?:=>|[:=])\s*)`),
		pg:    regexp.MustCompile(`(?i)\(([\w, ]*(?:` + alt + `)[\w, ]*)\)=\([^\n]*\)`),
	}
}

// message scrubs free text and cuts it to 1,024 bytes.
func (s *scrubber) message(text string) (out string) {
	defer func() {
		if recover() != nil {
			out = "[UNSCRUBBABLE]"
		}
	}()
	text = printable(text)
	text = maskAuthorization(text)
	text = maskCookies(text)
	text = s.maskKeyed(text)
	text = s.pg.ReplaceAllString(text, "($1)=("+filtered+")")
	text = maskPatterns(text)
	return cut(text, maxMessageBytes)
}

// printable removes invalid UTF-8 and control characters other than newline and tab.
func printable(text string) string {
	text = strings.ToValidUTF8(text, "")
	return strings.Map(func(r rune) rune {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f {
			return -1
		}
		return r
	}, text)
}

// cut limits text to limit bytes without splitting a character.
func cut(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	text = text[:limit]
	for !utf8.ValidString(text) && len(text) > 0 {
		text = text[:len(text)-1]
	}
	return text
}

func maskAuthorization(text string) string {
	return bearerRe.ReplaceAllStringFunc(text, func(m string) string {
		sub := bearerRe.FindStringSubmatch(m)
		scheme, space, cred := sub[1], sub[2], sub[3]
		if strings.EqualFold(scheme, "bearer") || (credLikeRe.MatchString(cred) && !camelRe.MatchString(cred)) {
			return scheme + space + filtered
		}
		return m
	})
}

// maskKeyed masks the value after every filtered key: a quoted string (plain or escaped
// JSON), a whole {...} or [...] container, or a run up to a delimiter.
func (s *scrubber) maskKeyed(text string) string {
	var out strings.Builder
	pos := 0
	for pos < len(text) {
		loc := s.keyed.FindStringSubmatchIndex(text[pos:])
		if loc == nil {
			break
		}
		matchEnd := pos + loc[1]
		valueStart := matchEnd
		valueEnd := valueEndAt(text, valueStart)
		if valueEnd <= valueStart {
			// Nothing maskable after the separator: keep it and move on.
			out.WriteString(text[pos:matchEnd])
			pos = matchEnd
			continue
		}
		out.WriteString(text[pos:valueStart])
		out.WriteString(filtered)
		pos = valueEnd
	}
	out.WriteString(text[pos:])
	return out.String()
}

// valueEndAt returns the byte offset just past the value starting at i (i if none).
func valueEndAt(text string, i int) int {
	rest := text[i:]
	switch {
	case strings.HasPrefix(rest, filtered):
		return i
	case deepEscaped.MatchString(rest):
		return len(text)
	case strings.HasPrefix(rest, `\"`):
		return i + escapedStringEnd(rest)
	case strings.HasPrefix(rest, "`"):
		if end := strings.IndexByte(rest[1:], '`'); end >= 0 {
			return i + end + 2 // a Go raw string has no escapes
		}
		return len(text)
	case schemeRe.MatchString(rest):
		// "Basic YTpi": the scheme is not the secret, the credential after it is.
		loc := schemeRe.FindStringIndex(rest)
		if strings.EqualFold(strings.TrimSpace(rest[:loc[1]]), "digest") {
			// Digest fields (username, nonce, response) are separated by spaces: mask the
			// whole value, to the end of the line.
			if nl := strings.IndexAny(rest, "\r\n"); nl >= 0 {
				return i + nl
			}
			return len(text)
		}
		return i + loc[1] + tokenEnd(rest[loc[1]:])
	case strings.HasPrefix(rest, `"`) || strings.HasPrefix(rest, `'`):
		if end := quotedEnd(rest); end > 0 {
			return i + end
		}
		return len(text) // closing quote cut off: the rest is still the secret
	}
	// A named struct: T{...}, pkg.T{...}, &T{...}.
	if j := namedStructStart(rest); j > 0 {
		return i + j + containerEnd(rest[j:])
	}
	// A struct, map or slice value: &{...}, map[...], {...}, [...], and Go syntax with a type
	// (map[string]string{...}, []T{...}), where [..] is the type and {..} the contents.
	open := 0
	for _, prefix := range []string{"&", "map"} {
		if strings.HasPrefix(rest[open:], prefix) {
			open += len(prefix)
		}
	}
	if open < len(rest) && (rest[open] == '{' || rest[open] == '[') {
		end := open
		for end < len(rest) && rest[end] == '[' {
			end += containerEnd(rest[end:])
			for end < len(rest) && (isWord(rest[end]) || rest[end] == '.' || rest[end] == '*') {
				end++
			}
		}
		if end < len(rest) && rest[end] == '{' {
			end += containerEnd(rest[end:])
		}
		return i + end
	}
	end := 0
	for end < len(rest) && !strings.ContainsRune(" \t\r\n,&;)}]", rune(rest[end])) {
		end++
	}
	return i + end
}

// quotedEnd returns the offset past a "..." or '...' string, or 0 when unterminated.
func quotedEnd(rest string) int {
	quote := rest[0]
	for i := 1; i < len(rest); i++ {
		switch rest[i] {
		case '\\':
			i++
		case quote:
			return i + 1
		}
	}
	return 0
}

// escapedStringEnd returns the offset past a JSON string that was itself put in a string
// (\"a b\"). Inside it \\\" is an escaped quote and \\\\ an escaped backslash.
func escapedStringEnd(rest string) int {
	i := 2
	for i < len(rest) {
		switch {
		case rest[i] != '\\':
			i++
		case strings.HasPrefix(rest[i:], `\\`):
			switch {
			case strings.HasPrefix(rest[i+2:], `\"`), strings.HasPrefix(rest[i+2:], `\\`):
				i += 4
			case i+2 < len(rest):
				i += 3
			default:
				i += 2
			}
		case strings.HasPrefix(rest[i:], `\"`):
			return i + 2
		default:
			i++
		}
	}
	return len(rest)
}

// containerEnd returns the offset just past the container starting at 0, counting brackets
// outside string literals. An unbalanced container runs to the end.
func containerEnd(rest string) int {
	depth := 0
	var quote byte
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		switch {
		case c == '\\':
			i++
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case c == '{' || c == '[':
			depth++
		case c == '}' || c == ']':
			depth--
			if depth <= 0 {
				return i + 1
			}
		}
	}
	return len(rest)
}

// urlQueryRe matches a URL's query: Go's own errors (net/url.Error) print the full URL,
// whose query often carries tokens or personal data.
var urlQueryRe = regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://[^\s?#"'<>]*)\?[^\s#"'<>]*`)

func maskPatterns(text string) string {
	text = urlQueryRe.ReplaceAllString(text, "${1}?"+filtered)
	text = urlCredsRe.ReplaceAllString(text, "${1}"+filtered+"@")
	text = maskAuthorization(text)
	text = jwtRe.ReplaceAllString(text, filtered)
	text = prefixedRe.ReplaceAllString(text, filtered)
	text = emailRe.ReplaceAllString(text, filtered)
	text = maskCards(text)
	return longRunRe.ReplaceAllStringFunc(text, func(run string) string {
		if secretish(run) {
			return filtered
		}
		return run
	})
}

// maskCards masks 13 to 19 digit runs (spaces and dashes allowed between digits) that are
// not part of a longer digit run.
func maskCards(text string) string {
	var out strings.Builder
	last := 0
	for _, loc := range cardRe.FindAllStringIndex(text, -1) {
		start, end := loc[0], loc[1]
		if (start > 0 && isDigit(text[start-1])) || (end < len(text) && isDigit(text[end])) {
			continue
		}
		out.WriteString(text[last:start])
		out.WriteString(filtered)
		last = end
	}
	out.WriteString(text[last:])
	return out.String()
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

// secretish: a long run is masked when it has a digit, or mixes upper and lower case without
// being a plain CamelCase name. Long lowercase snake_case names stay readable.
func secretish(run string) bool {
	switch {
	case run == filtered:
		return false
	case digitRe.MatchString(run):
		return true
	case camelRe.MatchString(run):
		return false
	default:
		return lowerRe.MatchString(run) && upperRe.MatchString(run)
	}
}

// keepPrintable is used for names (class, function, path): valid UTF-8 without control
// characters, cut to limit.
func keepPrintable(text string, limit int) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(text, ""))
	return cut(text, limit)
}

var schemeRe = regexp.MustCompile(`(?i)^(?:bearer|basic|token|digest)\s+`)

// tokenEnd is the length of the run up to a delimiter.
func tokenEnd(rest string) int {
	end := 0
	for end < len(rest) && !strings.ContainsRune(" \t\r\n,&;)}]", rune(rest[end])) {
		end++
	}
	return end
}

func isWord(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

var cookieRe = regexp.MustCompile(`(?i)\b(cookie)(\s*[:=]\s*)[^\r\n]*[^\s\r\n]`)

// maskCookies masks everything after "Cookie:" up to the end of the line: every cookie pair,
// not only the first.
func maskCookies(text string) string {
	return cookieRe.ReplaceAllStringFunc(text, func(m string) string {
		sub := cookieRe.FindStringSubmatch(m)
		return sub[1] + sub[2] + filtered
	})
}

// namedStructStart returns the offset of the "{" of a named struct literal (T{, pkg.T{, &T{,
// &pkg.T{), or 0.
func namedStructStart(rest string) int {
	j := 0
	if strings.HasPrefix(rest, "&") {
		j++
	}
	start := j
	for j < len(rest) && (isWord(rest[j]) || rest[j] == '.') {
		j++
	}
	if j > start && j < len(rest) && rest[j] == '{' && !isDigit(rest[start]) {
		return j
	}
	return 0
}
