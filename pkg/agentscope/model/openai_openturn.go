package model

import (
	"errors"
	"net/netip"
	"net/url"
	"strings"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/openturn"
)

// isOpenTurnEligibleBaseURL reports whether rawBaseURL targets a verified local
// or private OpenAI-compatible server that may honor open-turn assistant
// prefill (such as vLLM, SGLang, or llama.cpp). Official OpenAI, public remote
// hosts, and Ollama (hostname "ollama" or port 11434, which silently ignores
// unknown JSON fields with HTTP 200) are excluded.
func isOpenTurnEligibleBaseURL(rawBaseURL string) bool {
	rawBaseURL = strings.TrimSpace(rawBaseURL)
	if rawBaseURL == "" {
		return false
	}
	u, err := url.Parse(rawBaseURL)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || strings.HasPrefix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	// Ollama silently ignores continue_final_message and add_generation_prompt
	// and responds with HTTP 200, so exclude it before allowing local hosts.
	if u.Port() == "11434" || isOllamaHostname(host) {
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		return addr.IsLoopback() || addr.IsPrivate() || addr.IsUnspecified()
	}
	if strings.Contains(host, ":") {
		return false
	}
	if host == "localhost" || (len(host) > len(".localhost") && strings.HasSuffix(host, ".localhost")) {
		return true
	}
	if host == "host.docker.internal" ||
		(len(host) > len(".local") && strings.HasSuffix(host, ".local")) ||
		(len(host) > len(".internal") && strings.HasSuffix(host, ".internal")) {
		return true
	}
	return isDotlessLANHostname(host)
}

func isOllamaHostname(host string) bool {
	for _, label := range strings.Split(host, ".") {
		if label == "ollama" {
			return true
		}
	}
	return false
}

func isDotlessLANHostname(host string) bool {
	if host == "" || strings.ContainsAny(host, ".:") {
		return false
	}
	if isNumericIPv4Shorthand(host) {
		return false
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// isNumericIPv4Shorthand rejects decimal/octal (e.g. 134744072) and hex
// (e.g. 0x08080808) single-integer IPv4 forms that netip.ParseAddr does not
// parse as dotted quads.
func isNumericIPv4Shorthand(host string) bool {
	if strings.HasPrefix(host, "0x") && len(host) > 2 {
		for i := 2; i < len(host); i++ {
			c := host[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(host); i++ {
		if host[i] < '0' || host[i] > '9' {
			return false
		}
	}
	return true
}

// isOpenTurnRejection reports whether err indicates the server rejected
// open-turn prefill fields or a trailing assistant message (HTTP 400 or 422),
// excluding context-window overflow and content-policy errors.
func isOpenTurnRejection(err error) bool {
	if err == nil || IsContextLimitExceeded(err) {
		return false
	}
	var policy *ContentPolicyError
	if errors.As(err, &policy) {
		return false
	}
	return openturn.IsHTTPPrefillRejection(err)
}
