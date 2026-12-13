package units

import "testing"

func TestParseByteSize(t *testing.T) {
	tests := []struct {
		input   string
		want    uint64
		wantErr bool
	}{
		{input: "512M", want: 512 * MiB},
		{input: "1G", want: GiB},
		{input: "5GiB", want: 5 * GiB},
		{input: "2.5G", want: 2*GiB + 512*MiB},
		{input: "1024K", want: 1024 * KiB},
		{input: "1T", want: TiB},
		{input: "4096", want: 4096},
		{input: "2048B", want: 2048},
		{input: "", wantErr: true},
		{input: "-1G", wantErr: true},
		{input: "not-a-size", wantErr: true},
		{input: "NaNG", wantErr: true},
		{input: "18446744073709551616", wantErr: true},
	}

	for _, tc := range tests {
		got, err := ParseByteSize(tc.input)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseByteSize(%q) expected error, got %d", tc.input, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseByteSize(%q) unexpected error: %v", tc.input, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseByteSize(%q) = %d, want %d", tc.input, got, tc.want)
		}
	}
}

func TestFormatBytesGiB(t *testing.T) {
	if got := FormatBytesGiB(5 * GiB); got != "5.0GiB" {
		t.Fatalf("FormatBytesGiB(5GiB) = %q, want %q", got, "5.0GiB")
	}
	if got := FormatBytesGiB(2*GiB + 512*MiB); got != "2.5GiB" {
		t.Fatalf("FormatBytesGiB(2.5GiB) = %q, want %q", got, "2.5GiB")
	}
}
