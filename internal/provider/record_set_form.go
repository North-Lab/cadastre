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

func (m *recordSetModel) typed(f typedField) attr.Value {
	if set, ok := f.place(m).(*types.Set); ok {
		return *set
	}
	return *f.place(m).(*types.String)
}

func (m *recordSetModel) setTyped(f typedField, v attr.Value) {
	switch place := f.place(m).(type) {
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
func (m *recordSetModel) written(ctx context.Context) (set zones.RecordSet, known bool) {
	set.Type = m.Type.ValueString()
	f := m.field()
	if f != nil {
		set.Type = f.recordType.String()
	}
	if !isKnown(ctx, m.Values) {
		return set, false
	}
	// A typed field that is not known yet may turn out to be set, and make the type.
	if _, unknown := m.given(); f == nil && (m.Type.IsUnknown() || len(unknown) > 0) {
		return set, false
	}
	if !m.Values.IsNull() {
		return set, !m.Values.ElementsAs(ctx, &set.Values, false).HasError()
	}
	if f == nil {
		return set, true
	}
	if !isKnown(ctx, m.typed(*f)) {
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
	if set.Type != f.recordType.String() {
		return false
	}
	return zones.SameValues(set.Type, set.Values, f.values(v)) || f.view(set.Values).Equal(v)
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
	var config, plan recordSetResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	var state *recordSetResourceModel
	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	wanted, known := config.written(ctx)
	keepsState := known && state != nil && config.means(ctx, wanted, state.recordSetModel)
	switch {
	case keepsState:
		plan.planState(state.recordSetModel)
	case known:
		plan.planWritten(ctx, wanted, &resp.Diagnostics)
	default:
		plan.planUnknown(wanted.Type, config.Values)
	}
	plan.planConfigured(config.recordSetModel, keepsState)
	resp.Diagnostics.Append(resp.Plan.Set(ctx, plan)...)
	// The type is empty while it is not known, and then it may be another one.
	if state != nil && wanted.Type != state.Type.ValueString() {
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root("type"))
	}
}

// planState plans no change of the type and the values.
func (m *recordSetModel) planState(state recordSetModel) {
	m.Type, m.Values = state.Type, state.Values
	for _, f := range typedFields {
		m.setTyped(f, state.typed(f))
	}
}

func (m *recordSetModel) planWritten(ctx context.Context, wanted zones.RecordSet, diags *diag.Diagnostics) {
	values, problems := types.SetValueFrom(ctx, types.StringType, wanted.Values)
	diags.Append(problems...)
	m.Type, m.Values = typeOrUnknown(wanted.Type), values
	m.show(wanted.Values)
}

func typeOrUnknown(recordType string) types.String {
	if recordType == "" {
		return types.StringUnknown()
	}
	return types.StringValue(recordType)
}

// planUnknown plans values that are not known yet. The type is empty when it is
// not known either.
func (m *recordSetModel) planUnknown(recordType string, configured types.Set) {
	m.Type, m.Values = typeOrUnknown(recordType), configured
	if configured.IsNull() {
		m.Values = types.SetUnknown(types.StringType)
	}
	for _, f := range typedFields {
		if recordType == "" || f.recordType.String() == recordType {
			m.setTyped(f, f.unknown())
		} else {
			m.setTyped(f, f.null())
		}
	}
}

// planConfigured puts back what the configuration has, because OpenTofu refuses
// a plan with anything else. Only a value from the state may differ, so that
// another spelling plans nothing.
func (m *recordSetModel) planConfigured(config recordSetModel, isFromState bool) {
	for _, f := range typedFields {
		if v := config.typed(f); !v.IsNull() && (!isFromState || m.typed(f).IsNull()) {
			m.setTyped(f, v)
		}
	}
	if config.Type.IsUnknown() {
		m.Type = config.Type
	}
}

// means reports whether the state already has the values of a configuration.
func (m *recordSetModel) means(ctx context.Context, wanted zones.RecordSet, state recordSetModel) bool {
	held := zones.RecordSet{Type: state.Type.ValueString()}
	if state.Values.ElementsAs(ctx, &held.Values, false).HasError() {
		return false
	}
	if f := m.field(); f != nil && m.Values.IsNull() {
		return f.shows(m.typed(*f), held)
	}
	return wanted.Type == held.Type && zones.SameValues(held.Type, wanted.Values, held.Values)
}

// reportAtField adds the errors of a refused change, at the attributes that the
// configuration has.
func (m *recordSetModel) reportAtField(diags *diag.Diagnostics, summary string, err error) {
	var problems diag.Diagnostics
	report(&problems, summary, err)
	diags.Append(m.atField(problems)...)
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
		if at, ok := d.(diag.DiagnosticWithPath); ok && m.isLeftOut(at.Path()) {
			d = diag.WithPath(path.Root(f.name), diag.NewErrorDiagnostic(d.Summary(), d.Detail()))
		}
		moved.Append(d)
	}
	return moved
}

// isLeftOut reports whether a path is the type or the values, and the
// configuration does not have it.
func (m *recordSetModel) isLeftOut(at path.Path) bool {
	switch {
	case at.Equal(path.Root("type")):
		return m.Type.IsNull()
	case at.Equal(path.Root("values")):
		return m.Values.IsNull()
	}
	return false
}
