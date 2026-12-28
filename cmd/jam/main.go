package main

import (
	"os"

	"jam/internal/app"
)

func main() { os.Exit(app.Main(os.Args[1:])) }
