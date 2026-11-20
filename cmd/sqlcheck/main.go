package main

import (
	"github.com/adel-hadadi/sqlcheck"
	"golang.org/x/tools/go/analysis/singlechecker"
)

func main() {
	singlechecker.Main(sqlcheck.Analyzer)
}
