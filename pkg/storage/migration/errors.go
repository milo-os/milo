package migration

import (
	"errors"
	"fmt"
)

// errNeedsOperator marks a failure that running the step again won't fix.
var errNeedsOperator = errors.New("needs an operator")

// errNoLongerLeads marks a cutover another one superseded.
var errNoLongerLeads = errors.New("this one no longer leads")

func needsOperator(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errNeedsOperator, fmt.Sprintf(format, args...))
}
