package main

import (
	"os"

	"github.com/thepaulm/tentaicle/internal/probe"
)

func main() { os.Exit(probe.Main(os.Args[1:])) }
