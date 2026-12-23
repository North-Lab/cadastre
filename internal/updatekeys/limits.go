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

func parse(k Key) (key, error) {
	if !keyName.MatchString(k.Name) {
		return key{}, invalid("name", fmt.Errorf("%q must be letters, digits, hyphens and underscores, with dots between them", k.Name))
	}
	name, err := wire.ParseName(k.Name)
	if err != nil {
		return key{}, invalid("name", err)
	}
	if err := k.Algorithm.Check(); err != nil {
		return key{}, invalid("algorithm", err)
	}
	limits, err := parseLimits(k)
	return key{Key: k, canonicalName: name.Key(), limits: limits}, err
}

func parseLimits(k Key) (Limits, error) {
	if len(k.Zones) == 0 {
		return Limits{}, invalid("zones", errors.New("a key needs at least one zone"))
	}
	zones, err := parseEach("zones", k.Zones, func(text string) (wire.Name, error) {
		zone, err := wire.ParseName(text)
		return zone.Key(), err
	})
	if err != nil {
		return Limits{}, err
	}
	names, err := parseOptional("names", "name", k.Names, func(text string) (pattern, error) {
		p, err := parsePattern(text)
		if err == nil && !slices.ContainsFunc(zones, p.overlaps) {
			err = fmt.Errorf("%q matches no name in the key's zones", text)
		}
		return p, err
	})
	if err != nil {
		return Limits{}, err
	}
	types, err := parseOptional("types", "type", k.Types, wire.ParseType)
	return Limits{zones, names, types}, err
}

// parseOptional returns nil for a list that is left out. An empty one could be
// read as nothing or as everything.
func parseOptional[T comparable](field, kind string, texts []string, parseOne func(string) (T, error)) ([]T, error) {
	if texts != nil && len(texts) == 0 {
		return nil, invalid(field, fmt.Errorf("the list is empty; leave it out to allow every %s", kind))
	}
	return parseEach(field, texts, parseOne)
}

func parseEach[T comparable](field string, texts []string, parseOne func(string) (T, error)) ([]T, error) {
	var parsed []T
	for i, text := range texts {
		one, err := parseOne(text)
		if err == nil && slices.Contains(parsed, one) {
			err = fmt.Errorf("%q is there more than once", text)
		}
		if err != nil {
			return nil, invalid(fmt.Sprintf("%s[%d]", field, i), err)
		}
		parsed = append(parsed, one)
	}
	return parsed, nil
}

func invalid(field string, err error) error {
	return problem.New(problem.Invalid, field, err.Error())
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
