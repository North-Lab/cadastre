package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func idAttribute(description string) schema.StringAttribute {
	return schema.StringAttribute{
		Computed:      true,
		Description:   description,
		PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
	}
}

// textsAttribute is a set of strings that is empty by default.
func textsAttribute(description string) schema.SetAttribute {
	return schema.SetAttribute{
		Optional:    true,
		Computed:    true,
		ElementType: types.StringType,
		Default:     setdefault.StaticValue(types.SetValueMust(types.StringType, []attr.Value{})),
		Description: description,
	}
}

// textsOf reads a set of strings, which is empty if it is null.
func textsOf(ctx context.Context, set types.Set, diags *diag.Diagnostics) []string {
	texts := []string{}
	if !set.IsNull() {
		diags.Append(set.ElementsAs(ctx, &texts, false)...)
	}
	return texts
}

func newTexts(ctx context.Context, texts *[]string, diags *diag.Diagnostics) types.Set {
	if texts == nil {
		texts = &[]string{}
	}
	set, problems := types.SetValueFrom(ctx, types.StringType, *texts)
	diags.Append(problems...)
	return set
}
