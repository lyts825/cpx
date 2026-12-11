package main

import (
	"os"

	"cpx/internal/envshim"
)

func main() { os.Exit(envshim.Main(os.Args)) }
