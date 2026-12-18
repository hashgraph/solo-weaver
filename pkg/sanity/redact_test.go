// SPDX-License-Identifier: Apache-2.0

package sanity

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRedactSecrets(t *testing.T) {
	key := strings.Repeat("0123456789abcdef", 4)
	b64 := "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSUM="
	for _, tc := range []struct{ name, in, want string }{
		{"bootstrap token", "token: abcdef.0123456789abcdef", "token: [redacted token]"},
		{"bootstrap token after a space-separated flag", "--token abcdef.0123456789abcdef", "--token [redacted token]"},
		{"certificate key", "--certificate-key " + key, "--certificate-key [redacted key]"},
		{"certificate key alone on a line", "[upload-certs] Using certificate key:\n" + key, "[upload-certs] Using certificate key:\n[redacted key]"},
		{"certificate key in YAML", "  certificateKey: " + key, "  certificateKey: [redacted key]"},
		{"certificate key in JSON", `{"certificateKey":"` + key + `"}`, `{"certificateKey":"[redacted key]"}`},
		{"certificate key flag with =", "--certificate-key=" + key, "--certificate-key=[redacted key]"},
		{"certificate key whose label is cut off", "  " + key + "\nnext", "  [redacted key]\nnext"},
		{"PEM block", "a\n-----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY-----\nb", "a\n[redacted PEM block]\nb"},
		{"PEM block cut off at its end", "a\n-----BEGIN CERTIFICATE-----\nMIIE", "a\n[redacted PEM block]"},
		{"PEM block whose BEGIN is cut off", "MIIE\nAbCd\n-----END PRIVATE KEY-----\nb", "[redacted PEM block]\nb"},
		{"URL password", "pulling https://bob:hunter2@registry.example.com/v2/", "pulling https://bob:[redacted]@registry.example.com/v2/"},
		{"URL without a password kept", "https://bob@registry.example.com", "https://bob@registry.example.com"},
		{"kubeconfig client key data", "    client-key-data: " + b64, "    client-key-data: [redacted]"},
		{"kubeconfig client certificate data in JSON", `"client-certificate-data":"` + b64 + `"`, `"client-certificate-data":"[redacted]"`},
		{"password in YAML", "password: hunter2", "password: [redacted]"},
		{"password flag with =", "--password=hunter2 --yes", "--password=[redacted] --yes"},
		{"secret with =", "SECRET=s3cr3t", "SECRET=[redacted]"},
		{"API key in JSON", `{"apiKey": "k-123", "user": "bob"}`, `{"apiKey": "[redacted]", "user": "bob"}`},
		{"named token that is not a bootstrap token", "joinToken: abc123", "joinToken: [redacted]"},
		{"a bare value runs to the next space", "password=hunter2,user=bob next", "password=[redacted] next"},
		{"a quoted value with spaces", `password: "my secret pass"`, `password: "[redacted]"`},
		{"a single-quoted value with spaces", `password: 'my secret pass' next`, `password: '[redacted]' next`},
		{"a bare value with a semicolon", "--password=ab;cd", "--password=[redacted]"},
		{"a bare value with a quote and a comma", "password=pa'ss,word", "password=[redacted]"},
		{"a quoted value with an escaped quote", `password: "pa\"ss word" next`, `password: "[redacted]" next`},
		{"an unclosed quote masks to the end of the line", "password: \"my secret pass\nnext", "password: \"[redacted]\nnext"},
		{"escaped JSON", `{\"password\":\"hunter2\"}`, `{\"password\":\"[redacted]\"}`},
		{"escaped JSON with spaces", `{\"password\": \"my secret pass\"}`, `{\"password\": \"[redacted]\"}`},
		{"escaped JSON kubeconfig data", `\"client-key-data\":\"` + b64 + `\"`, `\"client-key-data\":\"[redacted]\"`},
		{"a quoted space-separated flag", `--password "my secret pass" --yes`, `--password "[redacted]" --yes`},
		{"a value that holds another key", "token: password: hunter2", "token: [redacted] [redacted]"},
		{"a key whose value is on the next line", "password:\nnext line", "password:\nnext line"},
		{"a flag whose value is on the next line", "--token\nnext line", "--token\nnext line"},
		{"an empty quoted value", `password: ""`, `password: ""`},
		{"bearer token", "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.e30.abc", "Authorization: Bearer [redacted]"},
		{"bearer in prose kept", "uses Bearer auth", "uses Bearer auth"},
		{"URL password with a raw @", "https://user:pa@ss@host/x", "https://user:[redacted]@host/x"},
		{"space-separated token flag", "--token abc123 --yes", "--token [redacted] --yes"},
		{"space-separated password flag", "--password hunter2", "--password [redacted]"},
		{"a flag that only starts with token kept", "--token-ttl 0", "--token-ttl 0"},
		{"64 hex chars inside a line kept", "container " + key + " exited", "container " + key + " exited"},
		{"image digest kept", "image@sha256:" + key, "image@sha256:" + key},
		{"container id kept", "cri-o://" + key, "cri-o://" + key},
		{"certificate authority data kept", "certificate-authority-data: " + b64, "certificate-authority-data: " + b64},
		{"plain kubeadm output", "[upgrade/version] You have chosen to change the cluster version to \"v1.34.13\"", "[upgrade/version] You have chosen to change the cluster version to \"v1.34.13\""},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.in)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, got, RedactSecrets(got), "masking again changes nothing")
		})
	}
}
