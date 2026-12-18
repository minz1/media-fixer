package agent

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	openai "github.com/sashabaranov/go-openai"

	"github.com/minz1/mendarr/internal/db"
)

type pseudonymizerKey struct{}

const (
	kindUser   = "user"
	kindDevice = "device"
	kindIP     = "ip"
	kindEmail  = "email"
	kindHost   = "host"

	minFreeTextLen  = 2
	submatchPair    = 2
	ipv6MatchCoords = 4
	cgnatOctet0     = 100
	cgnatOctet1Min  = 64
	cgnatOctet1Max  = 127
)

var (
	reAnyToken = regexp.MustCompile(
		`^(?:user|device|email|host)-[0-9]+$|^ip-[0-9]+(?:\s+\((?:loopback|private|cgnat|public|unspecified)\))?$`,
	)
	reTokenNumber = regexp.MustCompile(`^(?:user|device|ip|email|host)-([0-9]+)`)

	reUserPolicy = regexp.MustCompile(
		`(\bUser policy for\s+)(\\"|")?([^".\\\r\n]+?)(\\"|")?(\.|\s+Enable|\s+Remote|[,}]|$)`,
	)
	reAuthRequest = regexp.MustCompile(
		`(\bAuthentication request for\s+)(\\"|")?([^".\\\r\n]+?)(\\"|")?(\s+has\b|\s*\.|$)`,
	)
	reUserActionQuoted = regexp.MustCompile(
		`(?i)(\bUser\s+)(\\"|")([^"\\\r\n]+)(\\"|")` +
			`(\s+(?:has|logged|authenticated|started|stopped|finished|created|updated|playback)\b)`,
	)
	reUserActionBare = regexp.MustCompile(
		`(?i)(\bUser\s+)([^\s",.:;\\\r\n]+)` +
			`(\s+(?:has|logged|authenticated|started|stopped|finished|created|updated|playback)\b)`,
	)
	reUserKV = regexp.MustCompile(
		`(?i)(\b(?:UserName|user_name|username|Reported by)\b\s*\\?"?\s*[:=]\s*)` +
			`(\\"|")?([^",\\\r\n{}\]]+?)(\\"|")?([,\r\n}\]]|$)`,
	)
	reFoldedReporter = regexp.MustCompile(
		`(?m)^(\s*-\s+)([^\s\r\n][^\r\n]*?)(\s+via\s+(?:discord|seerr|web|api)\s+\()`,
	)

	reDeviceQuoted = regexp.MustCompile(
		`(?i)(\b(?:DeviceName|device_name|DeviceId|device_id|Device)\b\s*\\?"?\s*[:=]\s*)` +
			`(\\"|")([^"\\\r\n]*)(\\"|")`,
	)
	reDeviceBare = regexp.MustCompile(
		`(?i)(\b(?:DeviceName|device_name|DeviceId|device_id|Device)\b\s*[:=]\s*)([^,"\\\r\n{}\[\]]+)`,
	)

	reHostQuoted = regexp.MustCompile(
		`(?i)(\b(?:Hostname|host_name)\b\s*\\?"?\s*[:=]\s*)(\\"|")([^"\\\r\n]*)(\\"|")`,
	)
	reHostBare = regexp.MustCompile(
		`(?i)(\b(?:Hostname|host_name)\b\s*[:=]\s*)([^\s,"\\\r\n{}\[\]]+)`,
	)

	reDiscordMention = regexp.MustCompile(`<@!?([0-9]{15,22})>`)
	reEmail          = regexp.MustCompile(`\b[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}\b`)
	reVersionPrefix  = regexp.MustCompile(
		`(?i)(?:\b(?:version|ver|jellyfin|sonarr|radarr|bazarr|ffmpeg|v)\s*[:=/]?\s*\\?"?)$`,
	)
	reIPv4 = regexp.MustCompile(`\b(?:[0-9]{1,3}\.){3}[0-9]{1,3}\b`)
	reIPv6 = regexp.MustCompile(
		`(?i)(?:^|[^0-9a-f:])([0-9a-f]{0,4}(?::[0-9a-f]{0,4}){2,7}(?:\.[0-9]{1,3}){0,3})(?:[^0-9a-f:]|$)`,
	)
)

type freeTextMapping struct {
	needle string
	token  string
}

type detokenPair struct {
	token string
	real  string
}

type Pseudonymizer struct {
	mu           sync.Mutex
	byKindNorm   map[string]map[string]string
	tokenToReal  map[string]string
	bareIPToReal map[string]string
	aliases      map[string]string
	entries      []db.PseudonymEntry
	freeText     []freeTextMapping
	next         map[string]int
}

func NewPseudonymizer(seedUsers ...string) *Pseudonymizer {
	p := &Pseudonymizer{
		byKindNorm:   make(map[string]map[string]string),
		tokenToReal:  make(map[string]string),
		bareIPToReal: make(map[string]string),
		aliases:      make(map[string]string),
		next:         make(map[string]int),
	}
	for _, u := range seedUsers {
		p.TokenForUser(u)
	}
	return p
}

func LoadPseudonymizer(entries []db.PseudonymEntry) *Pseudonymizer {
	p := NewPseudonymizer()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range entries {
		if e.Kind == "" || e.Token == "" || e.RealValue == "" || e.NormValue == "" {
			continue
		}
		p.loadEntryLocked(e)
	}
	return p
}

func (p *Pseudonymizer) loadEntryLocked(e db.PseudonymEntry) {
	if p.byKindNorm[e.Kind] == nil {
		p.byKindNorm[e.Kind] = make(map[string]string)
	}
	if _, exists := p.byKindNorm[e.Kind][e.NormValue]; exists {
		return
	}
	p.byKindNorm[e.Kind][e.NormValue] = e.Token
	p.tokenToReal[e.Token] = e.RealValue
	p.entries = append(p.entries, e)
	if m := reTokenNumber.FindStringSubmatch(e.Token); len(m) == submatchPair {
		if n, err := strconv.Atoi(m[1]); err == nil && n > p.next[e.Kind] {
			p.next[e.Kind] = n
		}
	}
	if e.Kind == kindIP {
		if bare, _, ok := strings.Cut(e.Token, " "); ok {
			p.bareIPToReal[bare] = e.RealValue
		}
		return
	}
	if len(e.RealValue) >= minFreeTextLen {
		p.addFreeTextLocked(e.RealValue, e.Token)
	}
}

func withPseudonymizer(ctx context.Context, p *Pseudonymizer) context.Context {
	if p == nil {
		return ctx
	}
	return context.WithValue(ctx, pseudonymizerKey{}, p)
}

func pseudonymizerFrom(ctx context.Context) *Pseudonymizer {
	p, _ := ctx.Value(pseudonymizerKey{}).(*Pseudonymizer)
	return p
}

func (p *Pseudonymizer) Entries() []db.PseudonymEntry {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.entries)
}

func isSystemPrincipal(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "mendarr", "mendarr-agent", "media-agent", "media-fixer",
		"system", "owner", "admin", "user", string(ResyncUnknown), "none", "null", "anonymous",
		"jellyfin", "sonarr", "radarr", "bazarr", "decypharr", "seerr", "discord", "loki":
		return true
	default:
		return false
	}
}

func cleanPrincipal(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"'`)
	return strings.TrimSpace(s)
}

func (p *Pseudonymizer) TokenForUser(raw string) string {
	cleaned := cleanPrincipal(raw)
	if cleaned == "" || reAnyToken.MatchString(cleaned) || isSystemPrincipal(cleaned) {
		return cleaned
	}
	if p == nil {
		return "user-1"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if tok, ok := p.aliases[strings.ToLower(cleaned)]; ok {
		return tok
	}
	return p.allocLocked(kindUser, cleaned, strings.ToLower(cleaned), "")
}

func (p *Pseudonymizer) LinkUserAlias(canonicalUser, alias string) {
	if p == nil {
		return
	}
	a := cleanPrincipal(alias)
	if a == "" || reAnyToken.MatchString(a) || isSystemPrincipal(a) {
		return
	}
	tok := p.TokenForUser(canonicalUser)
	if !reAnyToken.MatchString(tok) {
		p.TokenForUser(a)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	norm := strings.ToLower(a)
	if _, exists := p.aliases[norm]; exists {
		return
	}
	p.aliases[norm] = tok
	if len(a) >= minFreeTextLen {
		p.addFreeTextLocked(a, tok)
	}
}

func (p *Pseudonymizer) TokenForDevice(raw string) string {
	cleaned := cleanPrincipal(raw)
	if cleaned == "" || reAnyToken.MatchString(cleaned) {
		return cleaned
	}
	if p == nil {
		return "device-1"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.allocLocked(kindDevice, cleaned, strings.ToLower(cleaned), "")
}

func (p *Pseudonymizer) TokenForHost(raw string) string {
	cleaned := cleanPrincipal(raw)
	if cleaned == "" || reAnyToken.MatchString(cleaned) || isSystemPrincipal(cleaned) ||
		strings.HasSuffix(strings.ToLower(cleaned), ".service") {
		return cleaned
	}
	if _, err := netip.ParseAddr(cleaned); err == nil {
		return p.TokenForIP(cleaned)
	}
	if p == nil {
		return "host-1"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.allocLocked(kindHost, cleaned, strings.ToLower(cleaned), "")
}

func (p *Pseudonymizer) TokenForEmail(raw string) string {
	cleaned := cleanPrincipal(raw)
	if cleaned == "" || reAnyToken.MatchString(cleaned) {
		return cleaned
	}
	if p == nil {
		return "email-1"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.allocLocked(kindEmail, cleaned, strings.ToLower(cleaned), "")
}

func (p *Pseudonymizer) TokenForIP(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || reAnyToken.MatchString(s) {
		return s
	}
	host := s
	port := ""
	if h, prt, err := net.SplitHostPort(s); err == nil {
		host, port = h, prt
	}
	addr, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return s
	}
	addr = addr.Unmap()
	canon := addr.String()
	class := classifyIPAddr(addr)
	if p == nil {
		tok := "ip-1 (" + class + ")"
		if port != "" {
			return tok + ":" + port
		}
		return tok
	}
	p.mu.Lock()
	tok := p.allocLocked(kindIP, canon, canon, class)
	p.mu.Unlock()
	if port != "" {
		return tok + ":" + port
	}
	return tok
}

func (p *Pseudonymizer) allocLocked(kind, realVal, normVal, ipClass string) string {
	if p.byKindNorm[kind] == nil {
		p.byKindNorm[kind] = make(map[string]string)
	}
	if existing, ok := p.byKindNorm[kind][normVal]; ok {
		return existing
	}
	p.next[kind]++
	bare := kind + "-" + strconv.Itoa(p.next[kind])
	tok := bare
	if kind == kindIP && ipClass != "" {
		tok = bare + " (" + ipClass + ")"
		p.bareIPToReal[bare] = realVal
	}
	p.byKindNorm[kind][normVal] = tok
	p.tokenToReal[tok] = realVal
	p.entries = append(p.entries, db.PseudonymEntry{
		Kind:      kind,
		Token:     tok,
		RealValue: realVal,
		NormValue: normVal,
	})
	if kind != kindIP && len(realVal) >= minFreeTextLen {
		p.addFreeTextLocked(realVal, tok)
	}
	return tok
}

func (p *Pseudonymizer) addFreeTextLocked(needle, token string) {
	low := strings.ToLower(needle)
	for _, existing := range p.freeText {
		if strings.ToLower(existing.needle) == low {
			return
		}
	}
	p.freeText = append(p.freeText, freeTextMapping{needle: needle, token: token})
	slices.SortFunc(p.freeText, func(a, b freeTextMapping) int {
		if len(a.needle) != len(b.needle) {
			return len(b.needle) - len(a.needle)
		}
		return strings.Compare(a.needle, b.needle)
	})
}

func (p *Pseudonymizer) Tokenize(text string) string {
	if text == "" {
		return ""
	}
	if p == nil {
		p = NewPseudonymizer()
	}
	out := p.tokenizeStructured(text)
	out = p.tokenizeFreeText(out)
	out = reDiscordMention.ReplaceAllStringFunc(out, func(m string) string {
		sub := reDiscordMention.FindStringSubmatch(m)
		if len(sub) < submatchPair {
			return m
		}
		return p.TokenForUser(sub[1])
	})
	out = reEmail.ReplaceAllStringFunc(out, p.TokenForEmail)
	out = p.tokenizeIPs(out)
	return out
}

func (p *Pseudonymizer) tokenizeStructured(text string) string {
	out := reUserKV.ReplaceAllStringFunc(text, func(m string) string {
		parts := reUserKV.FindStringSubmatch(m)
		return parts[1] + parts[2] + p.TokenForUser(parts[3]) + parts[4] + parts[5]
	})
	out = reFoldedReporter.ReplaceAllStringFunc(out, func(m string) string {
		parts := reFoldedReporter.FindStringSubmatch(m)
		return parts[1] + p.TokenForUser(parts[2]) + parts[3]
	})
	out = reAuthRequest.ReplaceAllStringFunc(out, func(m string) string {
		parts := reAuthRequest.FindStringSubmatch(m)
		return parts[1] + parts[2] + p.TokenForUser(parts[3]) + parts[4] + parts[5]
	})
	out = reUserPolicy.ReplaceAllStringFunc(out, func(m string) string {
		parts := reUserPolicy.FindStringSubmatch(m)
		return parts[1] + parts[2] + p.TokenForUser(parts[3]) + parts[4] + parts[5]
	})
	out = reUserActionQuoted.ReplaceAllStringFunc(out, func(m string) string {
		parts := reUserActionQuoted.FindStringSubmatch(m)
		return parts[1] + parts[2] + p.TokenForUser(parts[3]) + parts[4] + parts[5]
	})
	out = reUserActionBare.ReplaceAllStringFunc(out, func(m string) string {
		parts := reUserActionBare.FindStringSubmatch(m)
		return parts[1] + p.TokenForUser(parts[2]) + parts[3]
	})
	out = reDeviceQuoted.ReplaceAllStringFunc(out, func(m string) string {
		parts := reDeviceQuoted.FindStringSubmatch(m)
		return parts[1] + parts[2] + p.TokenForDevice(parts[3]) + parts[4]
	})
	out = reDeviceBare.ReplaceAllStringFunc(out, func(m string) string {
		parts := reDeviceBare.FindStringSubmatch(m)
		return parts[1] + p.TokenForDevice(parts[2])
	})
	out = reHostQuoted.ReplaceAllStringFunc(out, func(m string) string {
		parts := reHostQuoted.FindStringSubmatch(m)
		return parts[1] + parts[2] + p.TokenForHost(parts[3]) + parts[4]
	})
	out = reHostBare.ReplaceAllStringFunc(out, func(m string) string {
		parts := reHostBare.FindStringSubmatch(m)
		return parts[1] + p.TokenForHost(parts[2])
	})
	return out
}

func (p *Pseudonymizer) tokenizeFreeText(text string) string {
	p.mu.Lock()
	mappings := slices.Clone(p.freeText)
	p.mu.Unlock()
	if len(mappings) == 0 {
		return text
	}
	out := text
	for _, m := range mappings {
		out = replaceWordInsensitive(out, m.needle, m.token)
	}
	return out
}

func (p *Pseudonymizer) tokenizeIPs(text string) string {
	out := p.tokenizeIPv4(text)
	out = reIPv6.ReplaceAllStringFunc(out, func(m string) string {
		sub := reIPv6.FindStringSubmatchIndex(m)
		if len(sub) < ipv6MatchCoords {
			return m
		}
		cand := m[sub[2]:sub[3]]
		if !strings.Contains(cand, ":") {
			return m
		}
		addr, err := netip.ParseAddr(cand)
		if err != nil || !addr.Is6() {
			return m
		}
		return m[:sub[2]] + p.TokenForIP(cand) + m[sub[3]:]
	})
	return out
}

func (p *Pseudonymizer) tokenizeIPv4(text string) string {
	matches := reIPv4.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return text
	}
	var sb strings.Builder
	sb.Grow(len(text))
	pos := 0
	for _, m := range matches {
		start, end := m[0], m[1]
		sb.WriteString(text[pos:start])
		cand := text[start:end]
		if shouldSkipIPv4(text, start, end) {
			sb.WriteString(cand)
		} else if _, err := netip.ParseAddr(cand); err != nil {
			sb.WriteString(cand)
		} else {
			sb.WriteString(p.TokenForIP(cand))
		}
		pos = end
	}
	sb.WriteString(text[pos:])
	return sb.String()
}

func shouldSkipIPv4(text string, start, end int) bool {
	const minDottedPrefixOffset = 2
	if start >= minDottedPrefixOffset && text[start-1] == '.' && isDigitByte(text[start-2]) {
		return true
	}
	if end+1 < len(text) && text[end] == '.' && isDigitByte(text[end+1]) {
		return true
	}
	const prefixLookback = 24
	from := max(0, start-prefixLookback)
	return reVersionPrefix.MatchString(text[from:start])
}

func isDigitByte(b byte) bool {
	return b >= '0' && b <= '9'
}

func (p *Pseudonymizer) Detokenize(text string) string {
	if p == nil || text == "" {
		return text
	}
	pairs := p.detokenPairs()
	if len(pairs) == 0 {
		return text
	}
	out := text
	for _, pair := range pairs {
		out = replaceTokenExact(out, pair.token, pair.real)
	}
	return out
}

func (p *Pseudonymizer) DetokenizeJSON(raw string) string {
	if p == nil || raw == "" {
		return raw
	}
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return p.Detokenize(raw)
	}
	detok := p.detokenizeValue(v)
	b, err := json.Marshal(detok)
	if err != nil {
		return p.Detokenize(raw)
	}
	return string(b)
}

func (p *Pseudonymizer) detokenizeValue(v any) any {
	switch x := v.(type) {
	case string:
		return p.Detokenize(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = p.detokenizeValue(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = p.detokenizeValue(val)
		}
		return out
	default:
		return v
	}
}

func (p *Pseudonymizer) detokenPairs() []detokenPair {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.tokenToReal) == 0 && len(p.bareIPToReal) == 0 {
		return nil
	}
	pairs := make([]detokenPair, 0, len(p.tokenToReal)+len(p.bareIPToReal))
	for tok, realVal := range p.tokenToReal {
		pairs = append(pairs, detokenPair{token: tok, real: realVal})
	}
	for bare, realVal := range p.bareIPToReal {
		if _, exists := p.tokenToReal[bare]; !exists {
			pairs = append(pairs, detokenPair{token: bare, real: realVal})
		}
	}
	slices.SortFunc(pairs, func(a, b detokenPair) int {
		if len(a.token) != len(b.token) {
			return len(b.token) - len(a.token)
		}
		return strings.Compare(a.token, b.token)
	})
	return pairs
}

func (p *Pseudonymizer) TokenizeMessages(msgs []openai.ChatCompletionMessage) []openai.ChatCompletionMessage {
	if len(msgs) == 0 {
		return msgs
	}
	out := make([]openai.ChatCompletionMessage, len(msgs))
	for i, m := range msgs {
		m.Content = p.Tokenize(m.Content)
		m.Name = p.Tokenize(m.Name)
		if len(m.ToolCalls) > 0 {
			tcs := make([]openai.ToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				tc.Function.Arguments = p.Tokenize(tc.Function.Arguments)
				tcs[j] = tc
			}
			m.ToolCalls = tcs
		}
		out[i] = m
	}
	return out
}

func (p *Pseudonymizer) DetokenizeMessages(msgs []openai.ChatCompletionMessage) []openai.ChatCompletionMessage {
	if p == nil || len(msgs) == 0 {
		return msgs
	}
	out := make([]openai.ChatCompletionMessage, len(msgs))
	for i, m := range msgs {
		m.Content = p.Detokenize(m.Content)
		m.Refusal = p.Detokenize(m.Refusal)
		m.Name = p.Detokenize(m.Name)
		if len(m.ToolCalls) > 0 {
			tcs := make([]openai.ToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				tc.Function.Arguments = p.DetokenizeJSON(tc.Function.Arguments)
				tcs[j] = tc
			}
			m.ToolCalls = tcs
		}
		out[i] = m
	}
	return out
}

func (p *Pseudonymizer) DetokenizeFinding(res *DiagnosticResult) {
	if p == nil || res == nil {
		return
	}
	res.RootCause = p.Detokenize(res.RootCause)
	res.PrimaryReason = p.Detokenize(res.PrimaryReason)
	res.Outcome.Reason = p.Detokenize(res.Outcome.Reason)
	if len(res.EscalateParams) > 0 {
		if detok, ok := p.detokenizeValue(res.EscalateParams).(map[string]any); ok {
			res.EscalateParams = detok
		}
	}
}

func (p *Pseudonymizer) TokenizeRequest(req openai.ChatCompletionRequest) openai.ChatCompletionRequest {
	if p == nil {
		p = NewPseudonymizer()
	}
	req.Messages = p.TokenizeMessages(req.Messages)
	return req
}

func replaceTokenExact(text, token, replacement string) string {
	if !strings.Contains(text, token) {
		return text
	}
	var sb strings.Builder
	sb.Grow(len(text))
	pos := 0
	for {
		idx := strings.Index(text[pos:], token)
		if idx < 0 {
			sb.WriteString(text[pos:])
			return sb.String()
		}
		start := pos + idx
		end := start + len(token)
		if isTokenBoundary(text, start, end) {
			sb.WriteString(text[pos:start])
			sb.WriteString(replacement)
		} else {
			sb.WriteString(text[pos:end])
		}
		pos = end
	}
}

func isTokenBoundary(s string, start, end int) bool {
	if start > 0 && isTokenIdentByte(s[start-1]) {
		return false
	}
	if end < len(s) && isTokenIdentByte(s[end]) {
		return false
	}
	return true
}

func isTokenIdentByte(b byte) bool {
	return isIdentByte(b) || b == '-'
}

func replaceWordInsensitive(text, needle, replacement string) string {
	lowText := strings.ToLower(text)
	lowNeedle := strings.ToLower(needle)
	if !strings.Contains(lowText, lowNeedle) {
		return text
	}
	var sb strings.Builder
	sb.Grow(len(text))
	pos := 0
	for {
		idx := strings.Index(lowText[pos:], lowNeedle)
		if idx < 0 {
			sb.WriteString(text[pos:])
			return sb.String()
		}
		start := pos + idx
		end := start + len(needle)
		if isWordBoundary(text, start, end) {
			sb.WriteString(text[pos:start])
			sb.WriteString(replacement)
		} else {
			sb.WriteString(text[pos:end])
		}
		pos = end
	}
}

func isWordBoundary(s string, start, end int) bool {
	if start > 0 && isIdentByte(s[start-1]) {
		return false
	}
	if end < len(s) && isIdentByte(s[end]) {
		return false
	}
	return true
}

func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isCGNAT(addr netip.Addr) bool {
	if !addr.Is4() {
		return false
	}
	b := addr.As4()
	return b[0] == cgnatOctet0 && b[1] >= cgnatOctet1Min && b[1] <= cgnatOctet1Max
}

func classifyIPAddr(addr netip.Addr) string {
	addr = addr.Unmap()
	switch {
	case addr.IsLoopback():
		return "loopback"
	case addr.IsUnspecified():
		return "unspecified"
	case isCGNAT(addr):
		return "cgnat"
	case addr.IsPrivate() || addr.IsLinkLocalUnicast():
		return "private"
	default:
		return "public"
	}
}

func matchesAnyReporter(username string, reporters []string) bool {
	u := cleanPrincipal(username)
	if u == "" || isSystemPrincipal(u) {
		return false
	}
	for _, r := range reporters {
		rc := cleanPrincipal(r)
		if rc == "" || isSystemPrincipal(rc) {
			continue
		}
		if strings.EqualFold(u, rc) {
			return true
		}
	}
	return false
}
