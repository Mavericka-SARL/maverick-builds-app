package main

import (
	"os"
	"testing"

	"github.com/mavericks-engine/mavericks/internal/testdb"
)

// The command tests' database container goes with them (testdb.Run).
func TestMain(m *testing.M) { os.Exit(testdb.Run(m)) }
