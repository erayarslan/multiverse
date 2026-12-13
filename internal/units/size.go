package units

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

const (
	KiB = uint64(1024)
	MiB = 1024 * KiB
	GiB = 1024 * MiB
	TiB = 1024 * GiB
)

// ParseByteSize parses Multipass-style size strings such as "512M", "1G", "5GiB", or raw byte counts.
func ParseByteSize(s string) (uint64, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return 0, fmt.Errorf("empty byte size")
	}

	upper := strings.ToUpper(trimmed)
	suffixes := []struct {
		suffix string
		mult   uint64
	}{
		{"TIB", TiB},
		{"TB", TiB},
		{"T", TiB},
		{"GIB", GiB},
		{"GB", GiB},
		{"G", GiB},
		{"MIB", MiB},
		{"MB", MiB},
		{"M", MiB},
		{"KIB", KiB},
		{"KB", KiB},
		{"K", KiB},
		{"B", 1},
	}

	mult := uint64(1)
	numPart := upper
	for _, entry := range suffixes {
		if strings.HasSuffix(upper, entry.suffix) {
			mult = entry.mult
			numPart = strings.TrimSpace(strings.TrimSuffix(upper, entry.suffix))
			break
		}
	}

	val, err := strconv.ParseFloat(numPart, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
		return 0, fmt.Errorf("invalid byte size %q", s)
	}

	bytes := val * float64(mult)
	if bytes >= float64(math.MaxUint64) {
		return 0, fmt.Errorf("byte size overflow %q", s)
	}
	return uint64(math.Round(bytes)), nil
}

// FormatBytesGiB formats bytes as GiB with one decimal place (e.g. "4.0GiB").
func FormatBytesGiB(b uint64) string {
	return fmt.Sprintf("%.1fGiB", float64(b)/float64(GiB))
}
