package provider

import (
	"errors"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/problem"
)

const invalidConfiguration = "The configuration is invalid"

// reportInvalid adds an error for the mistake that one of the node's own rules
// found, if any.
func reportInvalid(diags *diag.Diagnostics, err error) {
	var refusal *problem.Problem
	switch {
	case errors.As(err, &refusal):
		addFault(diags, invalidConfiguration, refusal.Field, refusal.Reason)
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
