package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/Quentin-M/paddock/route"
	"github.com/Quentin-M/paddock/sys"
)

const routeUsage = `usage: paddock route place   (request JSON on stdin, placement JSON on stdout)`

func routeCmd(_ sys.Env, argv []string) (int, error) {
	if len(argv) != 1 || argv[0] != "place" {
		return 2, errors.New(routeUsage)
	}
	return routePlace(os.Stdin, os.Stdout)
}

func routePlace(in io.Reader, out io.Writer) (int, error) {
	var req route.Request
	if err := json.NewDecoder(in).Decode(&req); err != nil {
		return 2, fmt.Errorf("route place: read request: %w", err)
	}
	p := route.Place(req.Facts, req.Floor, req.Tiers, req.Reviewer)
	if p.Model == "" {
		return 2, fmt.Errorf("route place: tier %q has no model", p.Tier)
	}
	if err := json.NewEncoder(out).Encode(p); err != nil {
		return 1, fmt.Errorf("route place: write placement: %w", err)
	}
	return 0, nil
}
