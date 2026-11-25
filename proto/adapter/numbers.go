package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// JSON numbers on the wire are read the way JSON Schema reads them: by
// value, not by notation. 1, 1.0, 1e0 and 10e-1 are the same integer. The
// literal is read exactly; nothing is rounded before a check.

// MaxCostUSD is the largest usage.cost_usd, the same decimal as the
// "maximum" in schema/event.schema.json.
const MaxCostUSD = "1.7976931348623157e308"

var maxCost, _ = new(big.Rat).SetString(MaxCostUSD)

// decimal is an exact JSON number: ±coef × 10^exp, where coef has no
// leading or trailing zeros ("" for zero).
type decimal struct {
	neg  bool
	coef string
	exp  *big.Int
}

func parseDecimal(raw json.RawMessage) (decimal, error) {
	lit := string(bytes.TrimSpace(raw))
	if lit == "" || !json.Valid([]byte(lit)) || !(lit[0] == '-' || lit[0] >= '0' && lit[0] <= '9') {
		return decimal{}, fmt.Errorf("is not a number: %s", clip(lit))
	}
	d := decimal{neg: lit[0] == '-', exp: new(big.Int)}
	mant, exp, _ := strings.Cut(strings.ToLower(strings.TrimPrefix(lit, "-")), "e")
	if exp != "" {
		d.exp.SetString(strings.TrimPrefix(exp, "+"), 10) // valid JSON: digits only
	}
	whole, frac, _ := strings.Cut(mant, ".")
	digits := strings.TrimLeft(whole+frac, "0")
	coef := strings.TrimRight(digits, "0")
	d.exp.Sub(d.exp, big.NewInt(int64(len(frac))))
	d.exp.Add(d.exp, big.NewInt(int64(len(digits)-len(coef))))
	d.coef = coef
	return d, nil
}

// order is the number of digits before the decimal point of |d| (it may be
// zero or negative for |d| < 1): |d| is in [10^(order-1), 10^order).
func (d decimal) order() *big.Int {
	return new(big.Int).Add(d.exp, big.NewInt(int64(len(d.coef))))
}

// rat returns |d| exactly when its order is within ±limit, else nil.
// Only the first maxDigits digits are used; more reports whether any were
// dropped (they are never all zero).
func (d decimal) rat(limit int64, maxDigits int) (r *big.Rat, more bool) {
	o := d.order()
	if o.Cmp(big.NewInt(limit)) > 0 || o.Cmp(big.NewInt(-limit)) < 0 {
		return nil, false
	}
	coef := d.coef
	exp := new(big.Int).Set(d.exp)
	if len(coef) > maxDigits {
		exp.Add(exp, big.NewInt(int64(len(coef)-maxDigits)))
		coef, more = coef[:maxDigits], true
	}
	r, _ = new(big.Rat).SetString(coef + "e" + exp.String())
	return r, more
}

var errNotInt = errors.New("is not an integer")

// intValue reads a JSON integer that fits in an int64.
func intValue(raw json.RawMessage) (int64, error) {
	d, err := parseDecimal(raw)
	if err != nil {
		return 0, err
	}
	if d.coef == "" {
		return 0, nil
	}
	if d.exp.Sign() < 0 {
		return 0, fmt.Errorf("%w: %s", errNotInt, clip(string(raw)))
	}
	if d.order().Cmp(big.NewInt(19)) > 0 {
		return 0, fmt.Errorf("is outside the 64-bit integer range: %s", clip(string(raw)))
	}
	n, _ := new(big.Int).SetString(d.coef, 10)
	n.Mul(n, new(big.Int).Exp(big.NewInt(10), d.exp, nil))
	if d.neg {
		n.Neg(n)
	}
	if !n.IsInt64() {
		return 0, fmt.Errorf("is outside the 64-bit integer range: %s", clip(string(raw)))
	}
	return n.Int64(), nil
}

// costValue reads a JSON number in [0, MaxCostUSD].
func costValue(raw json.RawMessage) (float64, error) {
	d, err := parseDecimal(raw)
	if err != nil {
		return 0, err
	}
	switch {
	case d.coef == "":
		return 0, nil
	case d.neg:
		return 0, fmt.Errorf("is negative: %s", clip(string(raw)))
	}
	r, more := d.rat(400, 40)
	if r == nil {
		if d.order().Sign() > 0 {
			return 0, fmt.Errorf("is above %s: %s", MaxCostUSD, clip(string(raw)))
		}
		return 0, nil // positive and below 1e-400: 0 as a float64
	}
	if c := r.Cmp(maxCost); c > 0 || c == 0 && more {
		return 0, fmt.Errorf("is above %s: %s", MaxCostUSD, clip(string(raw)))
	}
	f, _ := r.Float64()
	return f, nil
}

// DecodeEvent reads one adapter line into an Event, reading numbers by
// value as the schema does (a step of 1.0 or 1e0 is step 1). It checks only
// what decoding needs: JSON types and integer ranges. Conformance applies
// the full rules.
func DecodeEvent(line []byte) (Event, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(line, &fields); err != nil {
		return Event{}, err
	}
	for _, name := range []string{"protocol", "step", "retry_after_s"} {
		if err := normalizeInt(fields, name); err != nil {
			return Event{}, err
		}
	}
	if u, has := fields["usage"]; has && string(bytes.TrimSpace(u)) != "null" {
		var uf map[string]json.RawMessage
		if err := json.Unmarshal(u, &uf); err != nil {
			return Event{}, fmt.Errorf("usage: %w", err)
		}
		for _, name := range []string{"input", "output", "cache_read", "cache_write"} {
			if err := normalizeInt(uf, name); err != nil {
				return Event{}, fmt.Errorf("usage: %w", err)
			}
		}
		if c, has := uf["cost_usd"]; has && string(bytes.TrimSpace(c)) != "null" {
			if _, err := costValue(c); err != nil {
				return Event{}, fmt.Errorf("usage: cost_usd %w", err)
			}
		}
		fields["usage"], _ = json.Marshal(uf)
	}
	norm, _ := json.Marshal(fields)
	var ev Event
	if err := json.Unmarshal(norm, &ev); err != nil {
		return Event{}, err
	}
	return ev, nil
}

func normalizeInt(fields map[string]json.RawMessage, name string) error {
	v, has := fields[name]
	if !has || string(bytes.TrimSpace(v)) == "null" {
		return nil
	}
	n, err := intValue(v)
	if err != nil {
		return fmt.Errorf("%s %w", name, err)
	}
	fields[name] = json.RawMessage(fmt.Sprint(n))
	return nil
}

func clip(s string) string {
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}
