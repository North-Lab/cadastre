package bootstrap

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"
)

func settingNames(table reflect.Type, prefix string) (names []string) {
	for field := range table.Fields() {
		name := field.Tag.Get("toml")
		switch {
		case name == "-":
		case field.Type.Kind() == reflect.Struct:
			names = append(names, settingNames(field.Type, prefix+name+".")...)
		default:
			names = append(names, prefix+name)
		}
	}
	return names
}

// The nixos check compares the same list with the options of the module.
func TestNixOSModuleHasEverySetting(t *testing.T) {
	const list = "../../nix/tests/settings.json"
	content, err := os.ReadFile(list)
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	if err := json.Unmarshal(content, &listed); err != nil {
		t.Fatal(err)
	}
	names := settingNames(reflect.TypeFor[File](), "")
	slices.Sort(names)
	slices.Sort(listed)
	if !slices.Equal(names, listed) {
		t.Errorf("the bootstrap file has the settings %q, but %s has %q; change it and nix/module.nix", names, list, listed)
	}
}
