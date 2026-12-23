package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/zones"
)

// A configuration writes its values in values or in one typed field. The plan
// and the state have both, so that changing from one to the other, or importing,
// plans nothing.

// place returns where a model has a typed field: a *types.Set or a *types.String.
func (m *recordSetModel) place(f typedField) any {
	switch f.name {
	case "a":
		return &m.A
	case "aaaa":
		return &m.AAAA
	case "caa":
		return &m.CAA
	case "cname":
		return &m.CNAME
	case "mx":
		return &m.MX
	case "srv":
		return &m.SRV
	case "txt":
		return &m.TXT
	}
	panic("there is no typed field " + f.name)
}

func (m *recordSetModel) typed(f typedField) attr.Value {
	if set, ok := m.place(f).(*types.Set); ok {
		return *set
	}
	return *m.place(f).(*types.String)
}

func (m *recordSetModel) setTyped(f typedField, v attr.Value) {
	switch place := m.place(f).(type) {
	case *types.Set:
		*place = v.(types.Set)
	case *types.String:
		*place = v.(types.String)
	}
}

// given returns the typed fields that a configuration has, and those that it
// may turn out to have.
func (m *recordSetModel) given() (known, unknown []typedField) {
	for _, f := range typedFields {
		switch v := m.typed(f); {
		case v.IsUnknown():
			unknown = append(unknown, f)
		case !v.IsNull():
			known = append(known, f)
		}
	}
	return known, unknown
}

// field returns the typed field that a configuration uses, if any.
func (m *recordSetModel) field() *typedField {
	known, unknown := m.given()
	switch {
	case len(known) > 0:
		return &known[0]
	case len(unknown) == 1 && m.Values.IsNull():
		return &unknown[0]
	}
	return nil
}

// written returns the type and values of a configuration, or false when they
// are not known yet.
func (m *recordSetModel) written(ctx context.Context) (zones.RecordSet, bool) {
	set := zones.RecordSet{Name: ".", Type: m.Type.ValueString()}
	f := m.field()
	if f != nil {
		set.Type = f.recordType.String()
	}
	switch _, unknown := m.given(); {
	case f == nil && (m.Type.IsUnknown() || len(unknown) > 0), !isKnown(ctx, m.Values):
		return set, false
	case !m.Values.IsNull():
		return set, !m.Values.ElementsAs(ctx, &set.Values, false).HasError()
	case f == nil:
		return set, true
	case !isKnown(ctx, m.typed(*f)):
		return set, false
	}
	set.Values = f.values(m.typed(*f))
	return set, true
}

func isKnown(ctx context.Context, v attr.Value) bool {
	value, err := v.ToTerraformValue(ctx)
	return err == nil && value.IsFullyKnown()
}

// checkForm finds a configuration that does not say, once, what the values are.
func (m *recordSetModel) checkForm(ctx context.Context, diags *diag.Diagnostics) {
	known, unknown := m.given()
	fault := func(attribute, reason string) {
		diags.AddAttributeError(path.Root(attribute), invalidConfiguration, reason)
	}
	switch {
	case len(known) > 1:
		fault(known[1].name, fmt.Sprintf("A record set has one type, so it cannot have both %s.", namesOf(known[:2])))
	case len(known) == 0 && len(unknown) == 0 && m.Values.IsNull():
		diags.AddError(invalidConfiguration, fmt.Sprintf("The record set has no values. Set values with type, or one of %s.", namesOf(typedFields)))
	case len(known) == 0 && len(unknown) == 0 && m.Type.IsNull():
		fault("values", "Set type too, because values can be of any type.")
	case len(known) == 1:
		f := known[0]
		if !m.Type.IsNull() && !m.Type.IsUnknown() && m.Type.ValueString() != f.recordType.String() {
			fault("type", fmt.Sprintf("%s makes the type %s. Leave out one of them.", f.name, f.recordType))
			return
		}
		if m.Values.IsNull() || !isKnown(ctx, m.typed(f)) {
			return
		}
		if set, ok := m.written(ctx); ok && !f.shows(m.typed(f), set) {
			fault("values", fmt.Sprintf("values and %s differ. Leave out one of them.", f.name))
		}
	}
}

// shows reports whether an attribute means the same as the values of a set.
func (f typedField) shows(v attr.Value, set zones.RecordSet) bool {
	return set.SameValues(zones.RecordSet{Name: ".", Type: f.recordType.String(), Values: f.values(v)}) ||
		set.Type == f.recordType.String() && f.view(set.Values).Equal(v)
}

// show fills the typed fields from the type and values.
func (m *recordSetModel) show(values []string) {
	for _, f := range typedFields {
		if f.recordType.String() == m.Type.ValueString() {
			m.setTyped(f, f.view(values))
		} else {
			m.setTyped(f, f.null())
		}
	}
}

// keepSpelling takes the typed fields of a model with the same values, where a
// name for example can be written in another way.
func (m *recordSetModel) keepSpelling(other recordSetModel) {
	if !m.Type.Equal(other.Type) || !m.Values.Equal(other.Values) {
		return
	}
	for _, f := range typedFields {
		if v := other.typed(f); !v.IsNull() && !v.IsUnknown() {
			m.setTyped(f, v)
		}
	}
}

// ModifyPlan plans the type, the values and every typed field from the one form
// that the configuration has. Values that only have another spelling than those
// in the state stay as they are there.
func (r *recordSetResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var config, plan recordSetModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	var state *recordSetModel
	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	isReplaced := plan.planValues(ctx, config, state, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.Plan.Set(ctx, plan)...)
	if isReplaced {
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root("type"))
	}
}

// planValues reports whether the type is not the one in the state.
func (m *recordSetModel) planValues(ctx context.Context, config recordSetModel, state *recordSetModel, diags *diag.Diagnostics) (isReplaced bool) {
	set, known := config.written(ctx)
	m.Type = types.StringValue(set.Type)
	if set.Type == "" {
		m.Type = types.StringUnknown()
	}
	switch {
	case known && state != nil && config.means(ctx, set, *state):
		m.Type, m.Values = state.Type, state.Values
		for _, f := range typedFields {
			m.setTyped(f, state.typed(f))
		}
	case known:
		values, problems := types.SetValueFrom(ctx, types.StringType, set.Values)
		diags.Append(problems...)
		m.Values = values
		m.show(set.Values)
	default:
		m.Values = config.Values
		if config.Values.IsNull() {
			m.Values = types.SetUnknown(types.StringType)
		}
		for _, f := range typedFields {
			if m.Type.IsUnknown() || f.recordType.String() == set.Type {
				m.setTyped(f, f.unknown())
			} else {
				m.setTyped(f, f.null())
			}
		}
	}
	isReplaced = state != nil && !m.Type.Equal(state.Type)
	// OpenTofu wants what is configured, unless the state has a value for it.
	kept := known && state != nil && m.Values.Equal(state.Values)
	for _, f := range typedFields {
		if v := config.typed(f); !v.IsNull() && (!kept || m.typed(f).IsNull()) {
			m.setTyped(f, v)
		}
	}
	if config.Type.IsUnknown() {
		m.Type = config.Type
	}
	return isReplaced
}

// means reports whether the state already has the values of a configuration.
func (m *recordSetModel) means(ctx context.Context, wanted zones.RecordSet, state recordSetModel) bool {
	held := zones.RecordSet{Name: ".", Type: state.Type.ValueString()}
	if state.Values.ElementsAs(ctx, &held.Values, false).HasError() {
		return false
	}
	if f := m.field(); f != nil && m.Values.IsNull() {
		return f.shows(m.typed(*f), held)
	}
	return wanted.SameValues(held)
}

// atField moves errors about the type or the values to the typed field that the
// configuration has instead.
func (m *recordSetModel) atField(from diag.Diagnostics) diag.Diagnostics {
	f := m.field()
	if f == nil {
		return from
	}
	var moved diag.Diagnostics
	for _, d := range from {
		var located diag.DiagnosticWithPath
		if at, ok := d.(diag.DiagnosticWithPath); ok {
			located = at
		}
		if located != nil && (located.Path().Equal(path.Root("values")) && m.Values.IsNull() || located.Path().Equal(path.Root("type")) && m.Type.IsNull()) {
			d = diag.WithPath(path.Root(f.name), diag.NewErrorDiagnostic(d.Summary(), d.Detail()))
		}
		moved.Append(d)
	}
	return moved
}
