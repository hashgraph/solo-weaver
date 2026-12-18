// SPDX-License-Identifier: Apache-2.0

package sanity

import (
	"regexp"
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
	// scheme://user:password@host keeps the user.
	urlUserinfo = regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://[^\s/:@]+:)[^\s/@]+(@)`)
	// kubeconfig key material: base64, not PEM-armored (YAML or JSON).
	kubeconfigData = regexp.MustCompile(`(?i)(client-(?:certificate|key)-data["']?\s*:\s*["']?)[A-Za-z0-9+/=_-]{16,}`)
	// password: x, secret=x, "apiKey": "x", --password=x. The value stops at
	// a quote, comma, semicolon or space.
	namedSecret = regexp.MustCompile(`(?i)(\b[\w.-]*(?:password|passwd|secret|token|api[-_]?key)[\w.-]*["']?\s*[:=]\s*["']?)[^\s"',;]+`)
	// Flags whose value follows a space: --token abc.
	secretFlag = regexp.MustCompile(`(?i)(--(?:token|join-token|password|certificate-key)\s+)\S+`)
)

// RedactSecrets masks secrets in text quoted to an operator, such as a
// command line or a command's output: PEM blocks, kubeadm bootstrap tokens
// and certificate keys, URL passwords, kubeconfig key data, and values named
// password, secret, token or API key. It masks generously, since the text is
// for reading, and masking its result again changes nothing.
func RedactSecrets(s string) string {
	s = pemBlock.ReplaceAllString(s, "[redacted PEM block]")
	s = pemBlockEnd.ReplaceAllString(s, "[redacted PEM block]")
	s = bootstrapToken.ReplaceAllString(s, "[redacted token]")
	s = certificateKey.ReplaceAllString(s, "${1}[redacted key]")
	s = keyAloneOnALine.ReplaceAllString(s, "${1}[redacted key]")
	s = urlUserinfo.ReplaceAllString(s, "${1}[redacted]${2}")
	s = kubeconfigData.ReplaceAllString(s, "${1}[redacted]")
	s = maskValue(namedSecret, s)
	return maskValue(secretFlag, s)
}

// maskValue masks what follows the first group of each match of re, unless
// an earlier rule has masked it already.
func maskValue(re *regexp.Regexp, s string) string {
	var b strings.Builder
	last := 0
	for _, m := range re.FindAllStringSubmatchIndex(s, -1) {
		if strings.HasPrefix(s[m[3]:m[1]], redactedPrefix) {
			continue
		}
		b.WriteString(s[last:m[3]])
		b.WriteString("[redacted]")
		last = m[1]
	}
	b.WriteString(s[last:])
	return b.String()
}
