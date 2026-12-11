// Command experiments measures what each of the gateway's protections is worth.
//
// Every experiment runs the real gateway over real HTTP against the mock
// provider, twice or three times: with a protection off and with it on. Numbers
// that depend on timing vary a little from run to run; the conclusions do not,
// and -check fails if one of them stops holding.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	out := flag.String("out", "results/experiments.json", "where to write the results")
	report := flag.String("report", "", "also write a Markdown report here")
	chart := flag.String("chart", "", "also write an SVG chart here")
	check := flag.Bool("check", false, "exit 1 if a conclusion no longer holds")
	only := flag.String("from", "", "render or check an existing results file instead of running")
	flag.Parse()

	var results Results
	if *only != "" {
		data, err := os.ReadFile(*only)
		must(err)
		must(json.Unmarshal(data, &results))
	} else {
		results = Results{
			Outage:   outage(),
			Noisy:    noisyNeighbour(),
			Budget:   budgetRace(),
			Cache:    cacheBurst(),
			Cancel:   hangUp(),
			Overhead: overhead(),
		}
		data, _ := json.MarshalIndent(results, "", " ")
		must(os.MkdirAll(filepath.Dir(*out), 0o755))
		must(os.WriteFile(*out, append(data, '\n'), 0o644))
	}
	fmt.Print(summary(results))
	if *report != "" {
		name := ""
		if *chart != "" {
			name = filepath.Base(*chart)
		}
		must(os.WriteFile(*report, []byte(markdown(results, name)), 0o644))
	}
	if *chart != "" {
		must(os.WriteFile(*chart, []byte(svg(results)), 0o644))
	}
	if *check {
		failures := verify(results)
		for _, f := range failures {
			fmt.Println("FAIL ", f)
		}
		if len(failures) > 0 {
			fmt.Println("CHECK FAILED")
			os.Exit(1)
		}
		fmt.Println("check passed")
	}
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "experiments:", err)
		os.Exit(1)
	}
}
