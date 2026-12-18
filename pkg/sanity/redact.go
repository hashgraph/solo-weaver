// SPDX-License-Identifier: Apache-2.0

package sanity

import (
	"regexp"
	"sort"
	"strings"
)

const redactedPrefix = "[redacted"

var (
	pemBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]+-----.*?(-----END [A-Z0-9 ]+-----|\z)`)
	// Text cut from a longer output can start inside a block, after its BEGIN line.
	pemBlockEnd    = regexp.MustCompile(`(?s)\A.*?-----END [A-Z0-9 ]+-----`)
	bootstrapToken = regexp.MustCompile(`\b[a-z0-9]{6}\.[a-z0-9]{16}\b`)
	// Flags, log lines, YAML (certificateKey: <key>) and JSON.
	certificateKey = regexp.MustCompile(`(?i)(certificate[-_ ]?key["']?\s*[:=]?\s*["']?)[0-9a-f]{64}\b`)
	// kubeadm prints a certificate key alone on the line after its label,
	// which cutting the text can drop.
	keyAloneOnALine = regexp.MustCompile(`(?m)^([ \t]*)[0-9a-f]{64}[ \t]*$`)
	// scheme://user:password@host keeps the user. A raw @ in the password
	// is invalid, but the greedy class still masks up to the last one.
	urlUserinfo = regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://[^\s/:@]+:)[^\s/]+(@)`)
	bearer      = regexp.MustCompile(`(?i)(\bbearer[ \t]+)[A-Za-z0-9._~+/=-]{8,}`)
	// The keys whose value is masked. A key can be quoted, also inside
	// escaped JSON, and neither a key nor its value crosses a line.
	secretKeys = []*regexp.Regexp{
		// password: x, secret=x, "apiKey": "x", --password=x.
		regexp.MustCompile(`(?i)\b[\w.-]*(?:password|passwd|secret|token|api[-_]?key)[\w.-]*\\?["']?[ \t]*[:=][ \t]*`),
		// kubeconfig key material: base64, not PEM-armored.
		regexp.MustCompile(`(?i)client-(?:certificate|key)-data\\?["']?[ \t]*:[ \t]*`),
		// Flags whose value follows a space: --token abc.
		regexp.MustCompile(`(?i)--(?:token|join-token|password|certificate-key)[ \t]+`),
	}
	// The value after a key, in its first group that matched: inside escaped,
	// double or single quotes; from an unclosed quote to the end of the line;
	// or bare, to the next space.
	secretValue = regexp.MustCompile(`\A(?:\\"([^"\n]*?)\\"|"((?:[^"\\\n]|\\.)*)"|'([^'\n]*)'|\\?["']([^\n]*)|(\S+))`)
)

// RedactSecrets masks secrets in text quoted to an operator, such as a
// command line or a command's output: PEM blocks, kubeadm bootstrap tokens
// and certificate keys, URL passwords, bearer tokens, kubeconfig key data,
// and values named password, secret, token or API key. It masks generously,
// since the text is for reading, and masking its result again changes
// nothing.
func RedactSecrets(s string) string {
	s = pemBlock.ReplaceAllString(s, "[redacted PEM block]")
	s = pemBlockEnd.ReplaceAllString(s, "[redacted PEM block]")
	s = bootstrapToken.ReplaceAllString(s, "[redacted token]")
	s = certificateKey.ReplaceAllString(s, "${1}[redacted key]")
	s = keyAloneOnALine.ReplaceAllString(s, "${1}[redacted key]")
	s = urlUserinfo.ReplaceAllString(s, "${1}[redacted]${2}")
	s = bearer.ReplaceAllString(s, "${1}[redacted]")
	return maskSecretValues(s)
}

// maskSecretValues masks the value after each secret key. The keys are found
// first, so a value that holds another key is masked with that key's value;
// overlapping values merge. A value an earlier rule masked is left as it is.
func maskSecretValues(s string) string {
	type span struct{ from, to int }
	var spans []span
	for _, key := range secretKeys {
		for _, k := range key.FindAllStringIndex(s, -1) {
			m := secretValue.FindStringSubmatchIndex(s[k[1]:])
			if m == nil {
				continue
			}
			for g := 2; g < len(m); g += 2 {
				if m[g] < 0 {
					continue
				}
				from, to := k[1]+m[g], k[1]+m[g+1]
				if from < to && !strings.HasPrefix(s[from:to], redactedPrefix) {
					spans = append(spans, span{from, to})
				}
				break
			}
		}
	}
	if len(spans) == 0 {
		return s
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].from < spans[j].from })
	var b strings.Builder
	last := 0
	for _, sp := range spans {
		if sp.to <= last {
			continue
		}
		if sp.from >= last {
			b.WriteString(s[last:sp.from])
			b.WriteString("[redacted]")
		}
		last = sp.to
	}
	b.WriteString(s[last:])
	return b.String()
}
