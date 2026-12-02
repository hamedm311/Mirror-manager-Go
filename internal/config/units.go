package config

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	day  = 24 * time.Hour
	year = 365 * day
)

var dayYearRe = regexp.MustCompile(`^([0-9]+)([dy])$`)

// ParseDuration parses Go durations ("30m", "2160h", "1h30m") plus whole
// "<n>d" (24h days) and "<n>y" (365-day years). Negative values are rejected.
func ParseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty duration")
	}
	if m := dayYearRe.FindStringSubmatch(s); m != nil {
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("duration %q: %w", s, err)
		}
		unit := day
		if m[2] == "y" {
			unit = year
		}
		if n > int64(math.MaxInt64/int64(unit)) {
			return 0, fmt.Errorf("duration %q overflows", s)
		}
		return time.Duration(n) * unit, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("duration %q: want e.g. 30m, 8h, 90d, 2y", s)
	}
	if d < 0 {
		return 0, fmt.Errorf("duration %q is negative", s)
	}
	return d, nil
}

// FormatDuration renders d in the shortest form ParseDuration accepts back.
func FormatDuration(d time.Duration) string {
	switch {
	case d == 0:
		return "0s"
	case d%year == 0:
		return strconv.FormatInt(int64(d/year), 10) + "y"
	case d%day == 0:
		return strconv.FormatInt(int64(d/day), 10) + "d"
	}
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// UnmarshalYAML implements yaml.Unmarshaler. Only string scalars are accepted:
// a bare number has no unit and is ambiguous.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: duration must be a string like \"30m\"", n.Line)
	}
	v, err := ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	d.Duration = v
	return nil
}

// MarshalYAML implements yaml.Marshaler.
func (d Duration) MarshalYAML() (any, error) { return FormatDuration(d.Duration), nil }

// String returns the YAML form.
func (d Duration) String() string { return FormatDuration(d.Duration) }

var sizeRe = regexp.MustCompile(`(?i)^([0-9]+)\s*([kmgtp]?)(i?b)?$`)

var sizeUnits = map[string]int64{"": 1, "K": 1 << 10, "M": 1 << 20, "G": 1 << 30, "T": 1 << 40, "P": 1 << 50}

// ParseSize parses "50G", "400M", "1KiB", "0" or a plain byte count. Units are binary
// and case-insensitive.
func ParseSize(s string) (Size, error) {
	s = strings.TrimSpace(s)
	m := sizeRe.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("size %q: want e.g. 0, 400M, 50G", s)
	}
	if m[2] == "" && len(m[3]) == 2 { // "1iB": binary suffix without a unit
		return 0, fmt.Errorf("size %q: want e.g. 0, 400M, 50G", s)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("size %q: %w", s, err)
	}
	mult := sizeUnits[strings.ToUpper(m[2])]
	if n > math.MaxInt64/mult {
		return 0, fmt.Errorf("size %q overflows", s)
	}
	return Size(n * mult), nil
}

// String renders s with the largest exact binary unit ("50G").
func (s Size) String() string {
	if s == 0 {
		return "0"
	}
	for _, u := range []string{"P", "T", "G", "M", "K"} {
		if m := sizeUnits[u]; int64(s)%m == 0 {
			return strconv.FormatInt(int64(s)/m, 10) + u
		}
	}
	return strconv.FormatInt(int64(s), 10)
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (s *Size) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: size must be a scalar like \"50G\"", n.Line)
	}
	v, err := ParseSize(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*s = v
	return nil
}

// MarshalYAML implements yaml.Marshaler.
func (s Size) MarshalYAML() (any, error) { return s.String(), nil }
