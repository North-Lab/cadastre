package test

import (
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/harness"
)

func TestHashedPasswordLogsIn(t *testing.T) {
	t.Parallel()
	const spaced = " päss word "
	longest := strings.Repeat("x", 72)
	for name, test := range map[string]struct{ input, password string }{
		"line":              {spaced + "\n", spaced},
		"Windows line":      {spaced + "\r\n", spaced},
		"no line ending":    {spaced, spaced},
		"longest permitted": {longest + "\n", longest},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hashed := harness.Run(t, test.input, "hash-password")
			if hashed.Code != 0 || strings.Contains(hashed.Stdout+hashed.Stderr, test.password) {
				t.Fatalf("exit code %d, stdout %q, stderr %q", hashed.Code, hashed.Stdout, hashed.Stderr)
			}
			config := harness.NewConfig(t)
			config.WriteFile(t, "admin.hash", hashed.Stdout)
			node := harness.Start(t, config)

			response, err := node.Client(harness.WithPassword(harness.AdminUser, test.password)).GetStatusWithResponse(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if response.JSON200 == nil {
				t.Fatalf("status answered %s", response.Status())
			}
		})
	}
}

func TestUnusablePasswordsAreRefused(t *testing.T) {
	t.Parallel()
	for name, input := range map[string]string{
		"nothing":   "",
		"empty":     "\n",
		"too long":  strings.Repeat("x", 73) + "\n",
		"two lines": "one\ntwo\n",
	} {
		result := harness.Run(t, input, "hash-password")
		if result.Code != 1 || result.Stdout != "" || result.Stderr == "" {
			t.Errorf("%s: exit code %d, stdout %q, stderr %q", name, result.Code, result.Stdout, result.Stderr)
		}
	}
}
