package updatekeys_test

import (
	"testing"

	"github.com/North-Lab/cadastre/internal/updatekeys"
)

func TestSignatureIsForgottenFiveMinutesAfterItIsTooOld(t *testing.T) {
	t.Parallel()
	const validUntil, last = 1000, 1000 + 5*60
	for received, isForgotten := range map[int64]bool{validUntil: false, last: false, last + 1: true} {
		store := updatekeys.NewStore()
		if !store.Use("aa", 700, validUntil) {
			t.Fatal("a new signature was refused")
		}
		store.Use("bb", received, received+300)
		if store.WasUsed("aa") == isForgotten {
			t.Errorf("at %d, forgetting the signature is not %v", received, isForgotten)
		}
		want := 2
		if isForgotten {
			want = 1
		}
		if held := store.Snapshot().Used; len(held) != want {
			t.Errorf("at %d, the snapshot has %+v", received, held)
		}
	}
}
