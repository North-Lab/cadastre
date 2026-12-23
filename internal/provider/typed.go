package provider

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	data "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/wire"
)

// typedField is an attribute that shows the values of one record type without
// zone-file syntax. It is another view of values, and never holds more (ADR 0012).
type typedField struct {
	name        string
	recordType  wire.Type
	description string
	// place returns where a model has the field: a *types.Set or a *types.String.
	place func(m *recordSetModel) any
	// parts are the attributes of each value, or empty when it is one string.
	parts []part
	// isOne is set for a type that has only one value for a name.
	isOne bool
	// write returns a value in zone-file syntax.
	write func(value attr.Value) string
	// read is the reverse. The data is what the text means.
	read func(text string, data wire.Data) attr.Value
}

type part struct {
	name, description string
	kind              attr.Type
}

var (
	caaParts = []part{
		{"flags", "0, or 128 if an authority that does not know the tag must refuse.", types.Int32Type},
		{"tag", "What the value is for, such as issue, issuewild or iodef.", types.StringType},
		{"value", "Such as the domain of an authority, without extra quotes.", types.StringType},
	}
	mxParts = []part{
		{"preference", "The lowest is tried first.", types.Int32Type},
		{"exchange", "The full name of the server, with its trailing dot.", types.StringType},
	}
	srvParts = []part{
		{"priority", "The lowest is tried first.", types.Int32Type},
		{"weight", "The share of clients among servers of one priority.", types.Int32Type},
		{"port", "The port of the service on the server.", types.Int32Type},
		{"target", "The full name of the server, with its trailing dot.", types.StringType},
	}
)

var typedFields = []typedField{
	{
		name: "a", recordType: wire.TypeA, description: "IPv4 addresses.",
		place: func(m *recordSetModel) any { return &m.A },
		write: plainText, read: asWritten,
	},
	{
		name: "aaaa", recordType: wire.TypeAAAA, description: "IPv6 addresses.",
		place: func(m *recordSetModel) any { return &m.AAAA },
		write: plainText, read: asWritten,
	},
	{
		name: "caa", recordType: wire.TypeCAA, description: "Which authorities may issue certificates.",
		place: func(m *recordSetModel) any { return &m.CAA },
		parts: caaParts,
		write: func(v attr.Value) string {
			attributes := v.(types.Object).Attributes()
			return wire.FormatCAA(attributes["flags"].(types.Int32).ValueInt32(), partText(v, "tag"), partText(v, "value"))
		},
		read: func(_ string, data wire.Data) attr.Value {
			flags, tag, value := data.CAA()
			return valueOf(caaParts, numberValue(flags), types.StringValue(tag), types.StringValue(value))
		},
	},
	{
		name: "cname", recordType: wire.TypeCNAME, description: "The full name that this name is an alias of, with its trailing dot.", isOne: true,
		place: func(m *recordSetModel) any { return &m.CNAME },
		write: func(v attr.Value) string { return wire.FormatName(plainText(v)) },
		read:  func(_ string, data wire.Data) attr.Value { return nameValue(data.Target()) },
	},
	{
		name: "mx", recordType: wire.TypeMX, description: "The servers that take mail for the name.",
		place: func(m *recordSetModel) any { return &m.MX },
		parts: mxParts,
		write: func(v attr.Value) string {
			return fmt.Sprintf("%s %s", partText(v, "preference"), wire.FormatName(partText(v, "exchange")))
		},
		read: func(_ string, data wire.Data) attr.Value {
			preference, exchange := data.MX()
			return valueOf(mxParts, numberValue(preference), nameValue(exchange))
		},
	},
	{
		name: "srv", recordType: wire.TypeSRV, description: "The servers of the service that the name stands for.",
		place: func(m *recordSetModel) any { return &m.SRV },
		parts: srvParts,
		write: func(v attr.Value) string {
			return fmt.Sprintf("%s %s %s %s", partText(v, "priority"), partText(v, "weight"), partText(v, "port"), wire.FormatName(partText(v, "target")))
		},
		read: func(_ string, data wire.Data) attr.Value {
			priority, weight, port, target := data.SRV()
			return valueOf(srvParts, numberValue(priority), numberValue(weight), numberValue(port), nameValue(target))
		},
	},
	{
		name: "txt", recordType: wire.TypeTXT, description: "Texts of any length, without extra quotes. One longer than 255 bytes is split into strings for DNS, which clients join again.",
		place: func(m *recordSetModel) any { return &m.TXT },
		write: func(v attr.Value) string { return wire.FormatText(plainText(v)) },
		read:  func(_ string, data wire.Data) attr.Value { return types.StringValue(data.Text()) },
	},
}

func plainText(v attr.Value) string { return v.(types.String).ValueString() }

func asWritten(text string, _ wire.Data) attr.Value { return types.StringValue(text) }

func nameValue(n wire.Name) attr.Value { return types.StringValue(wire.FormatName(string(n))) }

func numberValue[N uint8 | uint16](n N) attr.Value { return types.Int32Value(int32(n)) }

// partText returns the text of one part of an object.
func partText(v attr.Value, part string) string {
	switch p := v.(types.Object).Attributes()[part].(type) {
	case types.Int32:
		return fmt.Sprint(p.ValueInt32())
	case types.String:
		return p.ValueString()
	default:
		panic("there is no part " + part)
	}
}

func valueOf(parts []part, values ...attr.Value) attr.Value {
	attributes := map[string]attr.Value{}
	for i, p := range parts {
		attributes[p.name] = values[i]
	}
	return types.ObjectValueMust(partTypes(parts), attributes)
}

func partTypes(parts []part) map[string]attr.Type {
	kinds := map[string]attr.Type{}
	for _, p := range parts {
		kinds[p.name] = p.kind
	}
	return kinds
}

func (f typedField) elementType() attr.Type {
	if len(f.parts) == 0 {
		return types.StringType
	}
	return types.ObjectType{AttrTypes: partTypes(f.parts)}
}

func (f typedField) null() attr.Value {
	if f.isOne {
		return types.StringNull()
	}
	return types.SetNull(f.elementType())
}

func (f typedField) unknown() attr.Value {
	if f.isOne {
		return types.StringUnknown()
	}
	return types.SetUnknown(f.elementType())
}

// values writes a known attribute in zone-file syntax.
func (f typedField) values(v attr.Value) []string {
	if f.isOne {
		return []string{f.write(v)}
	}
	values := []string{}
	for _, element := range v.(types.Set).Elements() {
		if element.IsNull() {
			const invalidForEveryType = ""
			values = append(values, invalidForEveryType)
			continue
		}
		values = append(values, f.write(element))
	}
	return values
}

// view returns the attribute that shows the values, or null when they have
// something that it cannot show.
func (f typedField) view(values []string) attr.Value {
	var elements []attr.Value
	for _, value := range values {
		meaning, err := wire.ParseData(f.recordType, value)
		if err != nil {
			return f.null()
		}
		element := f.read(value, meaning)
		// Two TXT values can differ only in where their strings end.
		if !isText(element) || slices.ContainsFunc(elements, element.Equal) {
			return f.null()
		}
		elements = append(elements, element)
	}
	if !f.isOne {
		return types.SetValueMust(f.elementType(), elements)
	}
	if len(elements) != 1 {
		return f.null()
	}
	return elements[0]
}

// isText reports whether OpenTofu can hold a value, whose strings are UTF-8.
func isText(v attr.Value) bool {
	switch v := v.(type) {
	case types.String:
		return utf8.ValidString(v.ValueString())
	case types.Object:
		for _, part := range v.Attributes() {
			if !isText(part) {
				return false
			}
		}
	}
	return true
}

const oneOfTheFields = "It is another way to write values, and makes the type "

func (f typedField) attribute() schema.Attribute {
	description := f.description + " " + oneOfTheFields + f.recordType.String() + "."
	switch {
	case f.isOne:
		return schema.StringAttribute{Optional: true, Computed: true, Description: description}
	case len(f.parts) == 0:
		return schema.SetAttribute{Optional: true, Computed: true, ElementType: types.StringType, Description: description}
	}
	parts := map[string]schema.Attribute{}
	for _, p := range f.parts {
		if p.kind == types.Int32Type {
			parts[p.name] = schema.Int32Attribute{Required: true, Description: p.description}
		} else {
			parts[p.name] = schema.StringAttribute{Required: true, Description: p.description}
		}
	}
	return schema.SetNestedAttribute{
		Optional: true, Computed: true, Description: description,
		NestedObject: schema.NestedAttributeObject{Attributes: parts},
	}
}

func (f typedField) dataAttribute() data.Attribute {
	description := f.description + " It is null unless the type is " + f.recordType.String() + "."
	if f.isOne {
		return data.StringAttribute{Computed: true, Description: description}
	}
	return data.SetAttribute{Computed: true, ElementType: f.elementType(), Description: description}
}

func namesOf(fields []typedField) string {
	names := make([]string, len(fields))
	for i, f := range fields {
		names[i] = f.name
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
