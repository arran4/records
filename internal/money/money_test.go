package money

import (
	"testing"
)

func TestParseAndFormat(t *testing.T) {
	cases := []struct {
		raw       string
		currency  string
		want      int64
		formatted string
	}{
		{"86.40", "AUD", 8640, "86.40"},
		{"60", "AUD", 6000, "60.00"},
		{"-6.70", "AUD", -670, "-6.70"},
		{"1500", "JPY", 1500, "1500"},
		{"12.345", "KWD", 12345, "12.345"},
		{"0.05", "USD", 5, "0.05"},
	}
	for _, tc := range cases {
		got, err := ParseMajorToMinor(tc.raw, tc.currency)
		if err != nil {
			t.Fatalf("ParseMajorToMinor(%q, %q) unexpected error: %v", tc.raw, tc.currency, err)
		}
		if got != tc.want {
			t.Fatalf("ParseMajorToMinor(%q, %q) = %d, want %d", tc.raw, tc.currency, got, tc.want)
		}
		if fmtStr := FormatMinor(got, tc.currency); fmtStr != tc.formatted {
			t.Fatalf("FormatMinor(%d, %q) = %q, want %q", got, tc.currency, fmtStr, tc.formatted)
		}
	}

	if _, err := ParseMajorToMinor("12.345", "AUD"); err == nil {
		t.Fatal("expected error for 3 decimal places in AUD")
	}
	if _, err := ParseMajorToMinor("12.5", "JPY"); err == nil {
		t.Fatal("expected error for fractional JPY")
	}
}

func TestResolveAllocationsDeterministic(t *testing.T) {
	// 100 minor units split 3 equal ways -> largest remainder deterministic by PartyKey.
	res, err := ResolveAllocations(100, []AllocationInput{
		{PartyKey: "member:charlie", Method: MethodShares, Value: "1"},
		{PartyKey: "member:alice", Method: MethodShares, Value: "1"},
		{PartyKey: "member:bob", Method: MethodShares, Value: "1"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := map[string]int64{}
	var sum int64
	for _, r := range res {
		got[r.PartyKey] = r.ResolvedMinor
		sum += r.ResolvedMinor
	}
	if sum != 100 {
		t.Fatalf("sum = %d, want 100", sum)
	}
	if got["member:alice"] != 34 || got["member:bob"] != 33 || got["member:charlie"] != 33 {
		t.Fatalf("unexpected 3-way split tie-break: %+v", got)
	}

	// AUD 86.40 example line allocations:
	// Line 1: 2450 shares 1:1 -> 1225 / 1225
	l1, err := ResolveAllocations(2450, []AllocationInput{
		{PartyKey: "member:you", Method: MethodShares, Value: "1"},
		{PartyKey: "member:alex", Method: MethodShares, Value: "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if l1[0].ResolvedMinor != 1225 || l1[1].ResolvedMinor != 1225 {
		t.Fatalf("unexpected line 1: %+v", l1)
	}

	// Line 2: 1820 shares 1:1 -> 910 / 910
	// Line 3: 2350 percent 50 / 50 -> 1175 / 1175
	l3, err := ResolveAllocations(2350, []AllocationInput{
		{PartyKey: "member:you", Method: MethodPercent, Value: "50"},
		{PartyKey: "member:alex", Method: MethodPercent, Value: "50"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if l3[0].ResolvedMinor != 1175 || l3[1].ResolvedMinor != 1175 {
		t.Fatalf("unexpected line 3: %+v", l3)
	}

	// Line 4: 2020 amount You 2020 / Alex 0
	l4, err := ResolveAllocations(2020, []AllocationInput{
		{PartyKey: "member:you", Method: MethodAmount, Value: "2020"},
		{PartyKey: "member:alex", Method: MethodAmount, Value: "0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if l4[0].ResolvedMinor != 2020 || l4[1].ResolvedMinor != 0 {
		t.Fatalf("unexpected line 4: %+v", l4)
	}
	// Total You = 1225 + 910 + 1175 + 2020 = 5330; Alex = 1225 + 910 + 1175 + 0 = 3310.
}

func TestResolveAllocationsValidationErrors(t *testing.T) {
	if _, err := ResolveAllocations(100, []AllocationInput{
		{PartyKey: "member:a", Method: MethodAmount, Value: "60"},
		{PartyKey: "member:b", Method: MethodAmount, Value: "30"},
	}); err == nil {
		t.Fatal("expected mismatch error for sum 90 vs 100")
	}
	if _, err := ResolveAllocations(100, []AllocationInput{
		{PartyKey: "member:a", Method: MethodPercent, Value: "60"},
		{PartyKey: "member:b", Method: MethodPercent, Value: "30"},
	}); err == nil {
		t.Fatal("expected mismatch error for percent sum 90 vs 100")
	}
}
