package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"

	"github.com/North-Lab/cadastre/internal/wire"
)

// sameName reports whether two spellings are one name in DNS.
func sameName(a, b string) bool {
	if a == b {
		return true
	}
	first, errFirst := wire.ParseName(a)
	second, errSecond := wire.ParseName(b)
	return errFirst == nil && errSecond == nil && first.Key() == second.Key()
}

// replaceIfOtherName replaces an object whose name changes, but not when only
// the spelling does. An invalid name is left for the API to refuse, because a
// replacement would delete the object first.
func replaceIfOtherName() planmodifier.String {
	const description = "Another name replaces the object. Another spelling of the same name does not."
	return stringplanmodifier.RequiresReplaceIf(func(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
		if !req.PlanValue.IsUnknown() {
			if _, err := wire.ParseName(req.PlanValue.ValueString()); err != nil {
				return
			}
		}
		resp.RequiresReplace = req.PlanValue.IsUnknown() || !sameName(req.StateValue.ValueString(), req.PlanValue.ValueString())
	}, description, description)
}
