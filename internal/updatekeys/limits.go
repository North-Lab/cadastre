package updatekeys

import (
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/wire"
)

const (
	minSecretSize = 16
	maxSecretSize = 512
	anyBelow      = "*."
)

// Limits say what a key may change.
type Limits struct {
	key   wire.Name
	zones []wire.Name
	// names and types are nil when there is no limit.
	names []pattern
	types []wire.Type
}

// pattern is one name, or every name below it.
type pattern struct {
	name  wire.Name
	below bool
}

func (p pattern) matches(name wire.Name) bool {
	labels, ok := name.LabelsBelow(p.name)
	return ok && p.below == (len(labels) > 0)
}

func (l Limits) AllowsZone(zone wire.Name) bool { return slices.Contains(l.zones, zone.Key()) }

func (l Limits) AllowsName(name wire.Name) bool {
	return l.names == nil || slices.ContainsFunc(l.names, func(p pattern) bool { return p.matches(name.Key()) })
}

func (l Limits) AllowsType(recordType wire.Type) bool {
	return l.types == nil || slices.Contains(l.types, recordType)
}

// Check finds the mistakes that do not depend on what else exists. It does not
// look at the secret, for which there is ReadSecret.
func (k Key) Check() error {
	_, err := parse(k)
	return err
}

// ReadSecret decodes a secret, which is base64 as in other DNS software.
func ReadSecret(text string) ([]byte, error) {
	secret, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
	switch {
	case err != nil:
		// The error must not quote the secret.
		return nil, problem.New(problem.Invalid, "secret", fmt.Sprintf("the secret is not valid base64, as `openssl rand -base64 %d` prints", 2*minSecretSize))
	case len(secret) < minSecretSize:
		return nil, problem.New(problem.Invalid, "secret", fmt.Sprintf("the secret has %d bytes, and needs at least %d", len(secret), minSecretSize))
	case len(secret) > maxSecretSize:
		return nil, problem.New(problem.Invalid, "secret", fmt.Sprintf("the secret has %d bytes, and can have at most %d", len(secret), maxSecretSize))
	}
	return secret, nil
}

var keyName = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*\.?$`)

func parse(k Key) (Limits, error) {
	invalid := func(field string, err error) (Limits, error) {
		return Limits{}, problem.New(problem.Invalid, field, err.Error())
	}
	if !keyName.MatchString(k.Name) {
		return invalid("name", fmt.Errorf("%q must be letters, digits, hyphens and underscores, with dots between them", k.Name))
	}
	name, err := wire.ParseName(k.Name)
	if err != nil {
		return invalid("name", err)
	}
	if err := k.Algorithm.Check(); err != nil {
		return invalid("algorithm", err)
	}
	parsed := Limits{key: name.Key()}
	if len(k.Zones) == 0 {
		return invalid("zones", errors.New("a key needs at least one zone"))
	}
	for i, text := range k.Zones {
		zone, err := wire.ParseName(text)
		if err == nil && slices.Contains(parsed.zones, zone.Key()) {
			err = fmt.Errorf("%q is there more than once", text)
		}
		if err != nil {
			return invalid(fmt.Sprintf("zones[%d]", i), err)
		}
		parsed.zones = append(parsed.zones, zone.Key())
	}
	// An empty list could be read as nothing or as everything.
	if k.Names != nil && len(k.Names) == 0 {
		return invalid("names", errors.New("the list is empty; leave it out to allow every name"))
	}
	for i, text := range k.Names {
		p, err := parsePattern(text)
		if err == nil && slices.Contains(parsed.names, p) {
			err = fmt.Errorf("%q is there more than once", text)
		}
		if err == nil && !slices.ContainsFunc(parsed.zones, p.overlaps) {
			err = fmt.Errorf("%q matches no name in the key's zones", text)
		}
		if err != nil {
			return invalid(fmt.Sprintf("names[%d]", i), err)
		}
		parsed.names = append(parsed.names, p)
	}
	if k.Types != nil && len(k.Types) == 0 {
		return invalid("types", errors.New("the list is empty; leave it out to allow every type"))
	}
	for i, text := range k.Types {
		recordType, err := wire.ParseType(text)
		if err == nil && slices.Contains(parsed.types, recordType) {
			err = fmt.Errorf("%s is there more than once", text)
		}
		if err != nil {
			return invalid(fmt.Sprintf("types[%d]", i), err)
		}
		parsed.types = append(parsed.types, recordType)
	}
	return parsed, nil
}

func parsePattern(text string) (pattern, error) {
	rest, below := strings.CutPrefix(text, anyBelow)
	if strings.Contains(rest, "*") {
		return pattern{}, fmt.Errorf("%q has a * that is not its whole first label", text)
	}
	name, err := wire.ParseName(rest)
	return pattern{name.Key(), below}, err
}

// overlaps reports whether a name in the zone can match.
func (p pattern) overlaps(zone wire.Name) bool {
	_, inZone := p.name.LabelsBelow(zone)
	_, aboveZone := zone.LabelsBelow(p.name)
	return inZone || p.below && aboveZone
}
