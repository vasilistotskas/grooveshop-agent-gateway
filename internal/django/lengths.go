package django

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The longest text Django takes in each field of a request body stands on
// the field, as `contract:"maxLength=<n>"`: from Django's schema where it
// declares one, else from its model. It is read here, before anything is
// stored or sent, and written into the consumer contract, so the deploy
// gate refuses a Django that takes less.

// Overlong is a part of a submission that is longer than the store takes.
type Overlong struct {
	// Field is the request body's JSON name of it.
	Field string
	// Max is the most characters it may have, or for a list (Entries) the
	// most entries.
	Max     int
	Entries bool
}

// Text says what is wrong, of the part as its protocol names it.
func (o Overlong) Text(name string) string {
	if o.Entries {
		return fmt.Sprintf("%s lists more than the %d entries it may have.",
			name, o.Max)
	}
	return fmt.Sprintf("%s is longer than the %d characters the store takes.",
		name, o.Max)
}

// OverlongError refuses a submission for the parts that are too long: it is
// ErrValidation, as Django's own refusal of them would be. It never repeats
// a value.
type OverlongError struct{ Parts []Overlong }

func (e *OverlongError) Error() string {
	texts := make([]string, 0, len(e.Parts))
	for _, o := range e.Parts {
		texts = append(texts, o.Text(o.Field))
	}
	return strings.Join(texts, " ")
}

func (e *OverlongError) Unwrap() error { return ErrValidation }

// CheckLengths is nil for a request body whose texts all fit, else an
// *OverlongError that names each one that does not.
func CheckLengths(body any) error {
	var parts []Overlong
	overlong(reflect.ValueOf(body), &parts)
	if parts == nil {
		return nil
	}
	return &OverlongError{Parts: parts}
}

func overlong(v reflect.Value, parts *[]Overlong) {
	for v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return
	}
	for f, value := range v.Fields() {
		if f.Anonymous {
			overlong(value, parts)
			continue
		}
		most, ok := maxLength(f)
		if ok && utf8.RuneCountInString(value.String()) > most {
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			*parts = append(*parts, Overlong{Field: name, Max: most})
		}
	}
}

// maxLength reads the length a field's contract tag declares.
func maxLength(f reflect.StructField) (int, bool) {
	for v := range strings.SplitSeq(f.Tag.Get("contract"), ",") {
		if declared, ok := strings.CutPrefix(v, "maxLength="); ok {
			most, err := strconv.Atoi(declared)
			if err != nil || most <= 0 || f.Type.Kind() != reflect.String {
				panic(fmt.Sprintf("django: %s: %s is not the length of a text",
					f.Name, v))
			}
			return most, true
		}
	}
	return 0, false
}

// MaxCouponLength is the longest discount code a coupon can have.
func MaxCouponLength() int {
	f, _ := reflect.TypeFor[couponApply]().FieldByName("Code")
	most, _ := maxLength(f)
	return most
}
