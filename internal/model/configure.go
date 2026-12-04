package model

import (
	"fmt"
	"regexp"
	"strings"
)

// Configure describes one generated C/C++ header for a target.
type Configure struct {
	Header string  `toml:"header"`
	Public bool    `toml:"public"`
	Probes []Probe `toml:"probes"`
}

type Probe struct {
	Macro           string   `toml:"macro"`
	Kind            string   `toml:"kind"`
	Language        string   `toml:"language"`
	Header          string   `toml:"header"`
	Code            string   `toml:"code"`
	Symbol          string   `toml:"symbol"`
	SystemLibraries []string `toml:"system-libraries"`
}

var includeSpelling = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]*(/[A-Za-z0-9_][A-Za-z0-9_.+-]*)*$`)

func validateConfigure(config *Configure) error {
	if config == nil {
		return nil
	}
	if !includeSpelling.MatchString(config.Header) || strings.Contains(config.Header, "/") || !strings.HasSuffix(config.Header, ".h") {
		return fmt.Errorf("header %q must be a portable .h basename", config.Header)
	}
	if err := validatePath(config.Header, false, false); err != nil {
		return fmt.Errorf("header: %w", err)
	}
	if len(config.Probes) == 0 || len(config.Probes) > 128 {
		return fmt.Errorf("probes must contain 1 to 128 entries")
	}
	macros := make(map[string]bool, len(config.Probes))
	for i, probe := range config.Probes {
		if err := validateProbe(probe); err != nil {
			return fmt.Errorf("probes[%d]: %w", i, err)
		}
		if macros[probe.Macro] {
			return fmt.Errorf("probes[%d]: duplicate macro %q", i, probe.Macro)
		}
		macros[probe.Macro] = true
	}
	return nil
}

func validateProbe(probe Probe) error {
	if !macroName.MatchString(probe.Macro) {
		return fmt.Errorf("invalid macro %q", probe.Macro)
	}
	if probe.Language != "" && probe.Language != "c" && probe.Language != "c++" {
		return fmt.Errorf("language %q must be c or c++", probe.Language)
	}
	if probe.Header != "" && (!includeSpelling.MatchString(probe.Header) || validatePath(probe.Header, false, false) != nil) {
		return fmt.Errorf("invalid probe header %q", probe.Header)
	}
	switch probe.Kind {
	case "header":
		if probe.Header == "" || probe.Code != "" || probe.Symbol != "" || len(probe.SystemLibraries) != 0 {
			return fmt.Errorf("a header probe requires header and accepts no code, symbol or system-libraries")
		}
	case "compile":
		if strings.TrimSpace(probe.Code) == "" || len(probe.Code) > 64<<10 || strings.ContainsRune(probe.Code, 0) || probe.Header != "" || probe.Symbol != "" || len(probe.SystemLibraries) != 0 {
			return fmt.Errorf("a compile probe requires code of at most 64 KiB and accepts no header, symbol or system-libraries")
		}
	case "link":
		if !macroName.MatchString(probe.Symbol) || probe.Code != "" {
			return fmt.Errorf("a link probe requires a C identifier for symbol and accepts no code")
		}
		return validateIncludesAndFlags(nil, nil, nil, probe.SystemLibraries)
	default:
		return fmt.Errorf("unsupported kind %q", probe.Kind)
	}
	return nil
}
