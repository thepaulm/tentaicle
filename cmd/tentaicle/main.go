package main

import (
	"os"

	"github.com/thepaulm/tentaicle/internal/probe"
)

func main() { os.Exit(probe.Tentaicle(os.Args[1:])) }
