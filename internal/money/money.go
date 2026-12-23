package money

import (
	"fmt"
	"math"
	"math/big"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var currencyRegex = regexp.MustCompile(`^[A-Z]{3}$`)

var currencyExponents = map[string]int{
	"AUD": 2,
	"USD": 2,
	"EUR": 2,
	"GBP": 2,
	"NZD": 2,
	"CAD": 2,
	"SGD": 2,
	"CHF": 2,
	"HKD": 2,
	"CNY": 2,
	"INR": 2,
	"MYR": 2,
	"THB": 2,
	"IDR": 2,
	"PHP": 2,
	"SEK": 2,
	"NOK": 2,
	"DKK": 2,
	"PLN": 2,
	"ZAR": 2,
	"BRL": 2,
	"MXN": 2,
	"JPY": 0,
	"KRW": 0,
	"VND": 0,
	"TWD": 2,
	"KWD": 3,
	"BHD": 3,
	"OMR": 3,
	"JOD": 3,
}

// ValidateCurrency verifies that code is a 3-letter uppercase ISO 4217 code.
func ValidateCurrency(code string) error {
	if !currencyRegex.MatchString(code) {
		return fmt.Errorf("invalid ISO 4217 currency code %q", code)
	}
	return nil
}

// Exponent returns the number of decimal minor-unit digits for an ISO 4217 currency (default 2).
func Exponent(currency string) int {
	if exp, ok := currencyExponents[strings.ToUpper(strings.TrimSpace(currency))]; ok {
		return exp
	}
	return 2
}

// ParseMajorToMinor parses an exact decimal string in major currency units (e.g. "86.40" AUD)
// into integer minor units (e.g. 8640) using exact rational arithmetic (never float64).
func ParseMajorToMinor(raw, currency string) (int64, error) {
	if err := ValidateCurrency(currency); err != nil {
		return 0, err
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty money amount")
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return 0, fmt.Errorf("invalid decimal amount %q", raw)
	}
	exp := Exponent(currency)
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(exp)), nil)
	scaled := new(big.Rat).Mul(r, new(big.Rat).SetInt(scale))
	if !scaled.IsInt() {
		return 0, fmt.Errorf("amount %q has more than %d decimal places for %s", raw, exp, currency)
	}
	num := scaled.Num()
	if !num.IsInt64() {
		return 0, fmt.Errorf("amount %q overflows int64 minor units", raw)
	}
	return num.Int64(), nil
}

// FormatMinor formats integer minor units as an exact decimal string in major units.
func FormatMinor(minor int64, currency string) string {
	exp := Exponent(currency)
	if exp == 0 {
		return strconv.FormatInt(minor, 10)
	}
	neg := minor < 0
	var abs uint64
	if neg {
		abs = uint64(-(minor + 1)) + 1
	} else {
		abs = uint64(minor)
	}
	div := uint64(math.Pow10(exp))
	whole := abs / div
	frac := abs % div
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	fmt.Fprintf(&b, "%d.%0*d", whole, exp, frac)
	return b.String()
}

// ParseRat parses an exact decimal or rational string (e.g. "50", "33.333", "1/3") using big.Rat.
func ParseRat(raw string) (*big.Rat, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("empty numeric value")
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, fmt.Errorf("invalid numeric value %q", raw)
	}
	return r, nil
}

// AllocationMethod defines how an allocation input is interpreted.
type AllocationMethod string

const (
	MethodAmount  AllocationMethod = "amount"
	MethodPercent AllocationMethod = "percent"
	MethodShares  AllocationMethod = "shares"
)

// AllocationInput describes one participant's allocation rule on a line or whole expense.
type AllocationInput struct {
	PartyKey string
	Method   AllocationMethod
	Value    string // Exact decimal/rational string: minor units for amount, 0..100 for percent, relative weight for shares
}

// AllocationResult holds the deterministically resolved minor units for each participant.
type AllocationResult struct {
	PartyKey      string
	Method        AllocationMethod
	Value         string
	ResolvedMinor int64
}

// ResolveAllocations deterministically resolves participant allocations for targetMinor.
// It supports amount (exact minor units), percent (0..100), and shares (relative weights).
// Fractional minor units are allocated using Hamilton (largest remainder) rounding,
// breaking ties deterministically by lexicographical PartyKey order.
//
// If all entries are MethodAmount, their sum must equal targetMinor (exact check).
// If mixed MethodAmount + MethodPercent/MethodShares are supplied, fixed amounts are deducted
// from targetMinor before resolving percent/share entries, or if MethodPercent is used alone
// the percentages must sum to 100.
func ResolveAllocations(targetMinor int64, inputs []AllocationInput) ([]AllocationResult, error) {
	if len(inputs) == 0 {
		return nil, fmt.Errorf("no allocation inputs provided")
	}
	if targetMinor < 0 {
		return nil, fmt.Errorf("negative target minor units %d not supported for allocation", targetMinor)
	}

	type workItem struct {
		idx       int
		input     AllocationInput
		ratVal    *big.Rat
		exact     *big.Rat
		floored   int64
		remainder *big.Rat
	}

	items := make([]workItem, len(inputs))
	seen := make(map[string]bool, len(inputs))

	var hasAmount, hasPercent, hasShares bool
	fixedSum := int64(0)
	percentSum := new(big.Rat)
	shareSum := new(big.Rat)

	for i, in := range inputs {
		if in.PartyKey == "" {
			return nil, fmt.Errorf("allocation %d has empty party key", i)
		}
		if seen[in.PartyKey] {
			return nil, fmt.Errorf("duplicate participant %q in allocation", in.PartyKey)
		}
		seen[in.PartyKey] = true

		r, err := ParseRat(in.Value)
		if err != nil {
			return nil, fmt.Errorf("participant %q value %q: %w", in.PartyKey, in.Value, err)
		}
		if r.Sign() < 0 {
			return nil, fmt.Errorf("participant %q has negative allocation value %q", in.PartyKey, in.Value)
		}

		items[i] = workItem{idx: i, input: in, ratVal: r}

		switch in.Method {
		case MethodAmount:
			hasAmount = true
			if !r.IsInt() {
				return nil, fmt.Errorf("participant %q amount value %q must be integer minor units", in.PartyKey, in.Value)
			}
			v := r.Num()
			if !v.IsInt64() {
				return nil, fmt.Errorf("participant %q amount overflows int64", in.PartyKey)
			}
			amt := v.Int64()
			fixedSum += amt
			items[i].floored = amt
			items[i].remainder = new(big.Rat)
		case MethodPercent:
			hasPercent = true
			if r.Cmp(big.NewRat(100, 1)) > 0 {
				return nil, fmt.Errorf("participant %q percent %q exceeds 100", in.PartyKey, in.Value)
			}
			percentSum.Add(percentSum, r)
		case MethodShares, AllocationMethod("quantity"):
			hasShares = true
			shareSum.Add(shareSum, r)
		default:
			return nil, fmt.Errorf("unsupported allocation method %q", in.Method)
		}
	}

	if hasPercent && hasShares {
		return nil, fmt.Errorf("cannot mix percent and shares in the same allocation group")
	}

	if hasAmount && !hasPercent && !hasShares {
		if fixedSum != targetMinor {
			return nil, fmt.Errorf("amount allocations sum to %d, expected %d", fixedSum, targetMinor)
		}
		out := make([]AllocationResult, len(items))
		for i, it := range items {
			out[i] = AllocationResult{
				PartyKey:      it.input.PartyKey,
				Method:        it.input.Method,
				Value:         it.input.Value,
				ResolvedMinor: it.floored,
			}
		}
		return out, nil
	}

	remainingTarget := targetMinor - fixedSum
	if remainingTarget < 0 {
		return nil, fmt.Errorf("fixed amount allocations (%d) exceed target (%d)", fixedSum, targetMinor)
	}

	hundred := big.NewRat(100, 1)
	if hasPercent {
		if percentSum.Cmp(hundred) != 0 && !hasAmount {
			return nil, fmt.Errorf("percent allocations sum to %s, expected 100", percentSum.FloatString(6))
		}
		if hasAmount && percentSum.Cmp(hundred) != 0 {
			return nil, fmt.Errorf("percent allocations on remainder sum to %s, expected 100", percentSum.FloatString(6))
		}
	}
	if hasShares && shareSum.Sign() <= 0 {
		return nil, fmt.Errorf("share weights must sum to > 0")
	}

	remTargetRat := big.NewRat(remainingTarget, 1)
	flooredNonFixed := int64(0)
	var nonFixedIndices []int

	for i := range items {
		it := &items[i]
		if it.input.Method == MethodAmount {
			continue
		}
		var exact *big.Rat
		if it.input.Method == MethodPercent {
			// exact = remTarget * (pct / 100)
			exact = new(big.Rat).Mul(remTargetRat, new(big.Rat).Quo(it.ratVal, hundred))
		} else {
			// exact = remTarget * (share / shareSum)
			exact = new(big.Rat).Mul(remTargetRat, new(big.Rat).Quo(it.ratVal, shareSum))
		}
		it.exact = exact
		fl, rem := floorRat(exact)
		it.floored = fl
		it.remainder = rem
		flooredNonFixed += fl
		nonFixedIndices = append(nonFixedIndices, i)
	}

	leftover := remainingTarget - flooredNonFixed
	if leftover < 0 {
		return nil, fmt.Errorf("internal rounding error: negative leftover %d", leftover)
	}

	sort.Slice(nonFixedIndices, func(a, b int) bool {
		ia := items[nonFixedIndices[a]]
		ib := items[nonFixedIndices[b]]
		cmp := ia.remainder.Cmp(ib.remainder)
		if cmp != 0 {
			return cmp > 0 // largest remainder first
		}
		return ia.input.PartyKey < ib.input.PartyKey // deterministic tie-break
	})

	for k := int64(0); k < leftover; k++ {
		idx := nonFixedIndices[int(k)%len(nonFixedIndices)]
		items[idx].floored++
	}

	out := make([]AllocationResult, len(items))
	for i, it := range items {
		out[i] = AllocationResult{
			PartyKey:      it.input.PartyKey,
			Method:        it.input.Method,
			Value:         it.input.Value,
			ResolvedMinor: it.floored,
		}
	}
	return out, nil
}

func floorRat(r *big.Rat) (int64, *big.Rat) {
	num := new(big.Int).Set(r.Num())
	den := r.Denom()
	q, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	remRat := new(big.Rat).SetFrac(rem, den)
	return q.Int64(), remRat
}
