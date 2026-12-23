package zones_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

type noLimits struct{}

func (noLimits) AllowsZone(wire.Name) bool { return true }
func (noLimits) AllowsName(wire.Name) bool { return true }
func (noLimits) AllowsType(wire.Type) bool { return true }

// Every lookup waits while an update is made.
func TestUpdateWithManyValuesIsMadeQuickly(t *testing.T) {
	t.Parallel()
	store := zones.NewStore()
	apply(t, store, zone("z", "home.example"))
	var add, check zones.Update
	add.Zone, check.Zone = "home.example", "home.example"
	for i := range 1800 {
		value := fmt.Sprintf("10.0.%d.%d", i/256, i%256)
		add.Steps = append(add.Steps, zones.Step{Action: wire.AddValue, Name: "a.home.example", Type: "A", TTL: 60, Value: value, ID: "a"})
		check.Prerequisites = append(check.Prerequisites, zones.Prerequisite{Condition: wire.SetHolds, Name: "a.home.example", Type: "A", Value: value})
	}
	start := time.Now()
	for what, update := range []zones.Update{add, check} {
		if got, _, err := store.ApplyUpdate(owners.Owner{Kind: owners.UpdateKey, Name: "k"}, noLimits{}, update); err != nil || got.Code != wire.Success {
			t.Errorf("update %d gave %+v, %v", what, got, err)
		}
	}
	// It takes well under a second. With cubic work it takes about half a minute.
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("it took %s", took)
	}
}
