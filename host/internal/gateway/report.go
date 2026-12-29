package gateway

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"text/tabwriter"
)

// PrintUsage reads only the last atomically saved aggregates. It needs no
// credentials, network connection, running Host or writable state directory.
func PrintUsage(path string, out io.Writer) error {
	if path == "" {
		path = ".state/usage.json"
	}
	l, err := readLedger(path)
	if err != nil {
		return errors.New("cannot read saved usage")
	}
	all := make(map[string]counts)
	for _, day := range l.days {
		for vendor, c := range day {
			if !modelID.MatchString(vendor) {
				return errors.New("invalid usage vendor")
			}
			all[vendor] = all[vendor].plus(c)
		}
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "Period\tVendor\tCalls\tFailed\tInterrupted\tMeasured\tInput\tOutput\tCached")
	write := func(period string, byVendor map[string]counts) {
		var total counts
		row := func(vendor string, c counts) {
			fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\n", period, vendor, c.Calls,
				c.Failures, c.Interrupted, c.Measured, c.Input, c.Output, c.Cached)
		}
		for _, vendor := range slices.Sorted(maps.Keys(byVendor)) {
			row(vendor, byVendor[vendor])
			total = total.plus(byVendor[vendor])
		}
		row("Total", total)
	}
	day := today()
	write(day, l.days[day])
	write("All time", all)
	return w.Flush()
}
