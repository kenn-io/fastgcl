package commands

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"

	"github.com/ldez/grignotin/goenv"
	"golang.org/x/mod/modfile"
)

// goModSettings returns a digest of the main go.mod without its requirements,
// or "" when there is no readable go.mod.
func goModSettings() string {
	values, err := goenv.Get(context.Background(), goenv.GOMOD)
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(values[goenv.GOMOD])
	if err != nil {
		return ""
	}
	f, err := modfile.ParseLax("go.mod", data, nil)
	if err != nil {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	}

	h := sha256.New()
	write := func(tokens []string) { fmt.Fprintf(h, "%q\n", tokens) }
	for _, stmt := range f.Syntax.Stmt {
		switch stmt := stmt.(type) {
		case *modfile.Line:
			if !isRequirement(stmt.Token) {
				write(stmt.Token)
			}
		case *modfile.LineBlock:
			if !isRequirement(stmt.Token) {
				write(stmt.Token)
				for _, line := range stmt.Line {
					write(line.Token)
				}
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func isRequirement(tokens []string) bool {
	return len(tokens) > 0 && (tokens[0] == "require" || tokens[0] == "exclude")
}
