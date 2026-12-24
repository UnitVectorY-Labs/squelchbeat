package main

import "fmt"

// Version is set at build time via -ldflags.
var Version = "dev"

func main() {
	fmt.Printf("squelchbeat %s\n", Version)
}
