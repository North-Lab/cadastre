package provider

import (
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestTypedFieldsKeepTheEscapesOfNames(t *testing.T) {
	t.Parallel()
	for _, name := range []string{`a\092b.home.example.`, `a\092046b.home.example.`, `caf\195\169.home.example.`, `HP\032Printer.home.example.`} {
		for field, front := range map[string]string{"cname": "", "mx": "10 ", "srv": "0 5 5060 "} {
			f := typedFields[slices.IndexFunc(typedFields, func(f typedField) bool { return f.name == field })]
			view := f.view([]string{front + name})
			var shown attr.Value = view
			if set, ok := view.(types.Set); ok && len(set.Elements()) == 1 {
				parts := set.Elements()[0].(types.Object).Attributes()
				shown = parts[map[string]string{"mx": "exchange", "srv": "target"}[field]]
			}
			if !shown.Equal(types.StringValue(name)) {
				t.Errorf("%s shows %s as %s", field, name, view)
				continue
			}
			if got := f.values(view); len(got) != 1 || strings.TrimPrefix(got[0], front) != name {
				t.Errorf("%s writes %s back as %q", field, name, got)
			}
		}
	}
}
