package provider

import (
	"errors"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/zones"
)

const invalidConfiguration = "The configuration is invalid"

// check applies the rules that a node would, except those that depend on what
// else exists.
func check(diags *diag.Diagnostics, change zones.Change) {
	err := change.Check()
	var problem *zones.Problem
	switch {
	case errors.As(err, &problem):
		addFault(diags, invalidConfiguration, problem.Field, problem.Reason)
	case err != nil:
		diags.AddError(invalidConfiguration, err.Error())
	}
}

func checkSeconds(diags *diag.Diagnostics, field string, value types.Int32) uint32 {
	if value.ValueInt32() < 0 {
		addFault(diags, invalidConfiguration, field, "it cannot be negative")
		return 0
	}
	return uint32(value.ValueInt32())
}
