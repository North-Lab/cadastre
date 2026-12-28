package replicated_test

import (
	"testing"

	"github.com/North-Lab/cadastre/internal/replicated"
)

func TestOtherTellsAMistakeFromAnEmptyPart(t *testing.T) {
	t.Parallel()
	others := replicated.Others{"empty": "", "full": "x", "number": 1}
	for name, want := range map[string]string{"empty": "", "full": "x"} {
		if got, err := replicated.Other[string](others, name); err != nil || got != want {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}
	for _, name := range []string{"missing", "number"} {
		if got, err := replicated.Other[string](others, name); err == nil {
			t.Errorf("%s: got %q and no error", name, got)
		}
	}
	if _, err := replicated.Other[string](nil, "empty"); err == nil {
		t.Error("no parts at all have an empty one")
	}
}
