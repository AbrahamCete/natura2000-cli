package forestry

import (
	"errors"
	"math"
	"math/big"
	"strconv"
)

const (
	maxDecimalTokenLen    = 64
	maxDecimalAbsExponent = 64
)

// parseDecimalRat parses a strict RFC 8259 number token exactly. Length and exponent caps
// keep hostile tokens from expanding into huge rationals.
func parseDecimalRat(s string) (*big.Rat, error) {
	if len(s) == 0 || len(s) > maxDecimalTokenLen {
		return nil, errors.New("expected a decimal number")
	}
	i := 0
	digits := func() int {
		start := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		return i - start
	}
	if s[i] == '-' {
		i++
	}
	intStart := i
	n := digits()
	if n == 0 {
		return nil, errors.New("expected a decimal number")
	}
	if n > 1 && s[intStart] == '0' {
		return nil, errors.New("leading zeros are not allowed")
	}
	if i < len(s) && s[i] == '.' {
		i++
		if digits() == 0 {
			return nil, errors.New("expected digits after the decimal point")
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expStart := i
		if digits() == 0 {
			return nil, errors.New("expected exponent digits")
		}
		if exp, err := strconv.Atoi(s[expStart:i]); err != nil || exp > maxDecimalAbsExponent {
			return nil, errors.New("exponent out of range")
		}
	}
	if i != len(s) {
		return nil, errors.New("expected a decimal number")
	}
	rat, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, errors.New("expected a decimal number")
	}
	return rat, nil
}

func ratToFloat(r *big.Rat) (float64, error) {
	f, _ := r.Float64()
	if math.IsInf(f, 0) || (f == 0 && r.Sign() != 0) {
		return 0, errors.New("number out of range")
	}
	return f, nil
}
