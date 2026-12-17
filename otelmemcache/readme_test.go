package otelmemcache_test

import (
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The README's Go snippets are type-checked here, in the one module that can
// import every package they use. A snippet is a fragment: it is wrapped in a
// function, with the names the README leaves implicit (servers, client, ctx,
// tracerProvider, and the application functions a snippet calls) declared
// around it, and a snippet that is a struct field (`Breaker: ...,`) is placed
// in a memcache.Config literal. Unused variables and imports are soft errors
// and are ignored.

var (
	readmeGoBlock   = regexp.MustCompile("(?ms)^```go\n(.*?)^```")
	readmeImport    = regexp.MustCompile(`(?m)^import "([^"]+)"\n`)
	readmeImportSet = regexp.MustCompile(`(?ms)^import \((.*?)\)\n`)
	readmeQuoted    = regexp.MustCompile(`"([^"]+)"`)
	readmeField     = regexp.MustCompile(`^\s*[A-Z]\w*:\s`)
)

// readmeImports are imported by every snippet, whether it names them or not.
var readmeImports = []string{
	"context",
	"fmt",
	"log",
	"time",
	"github.com/pior/memcache",
	"github.com/pior/memcache/meta",
	"go.opentelemetry.io/otel/trace",
}

const readmeImplicit = `
var (
	servers        memcache.Servers
	client         *memcache.Client
	ctx            context.Context
	tracerProvider trace.TracerProvider

	use                func(key string, value []byte)
	loadAndCache       func(key string)
	loadWithoutCaching func(key string)
)
`

func TestReadmeSnippetsCompile(t *testing.T) {
	readme, err := os.ReadFile("../README.md")
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("README.md is not part of the otelmemcache module zip")
	}
	if err != nil {
		t.Fatal(err)
	}
	blocks := readmeGoBlock.FindAllSubmatchIndex(readme, -1)
	if len(blocks) == 0 {
		t.Fatal("no Go snippet found in README.md")
	}

	fset := token.NewFileSet()
	imp := exportDataImporter(t, fset)

	for _, block := range blocks {
		line := strings.Count(string(readme[:block[0]]), "\n") + 1
		t.Run(fmt.Sprintf("line %d", line), func(t *testing.T) {
			src := readmeSnippetFile(string(readme[block[2]:block[3]]))
			file, err := parser.ParseFile(fset, "snippet.go", src, 0)
			if err != nil {
				t.Fatalf("README.md line %d: %v\n%s", line, err, src)
			}
			conf := types.Config{
				Importer: imp,
				Error: func(err error) {
					if terr, ok := errors.AsType[types.Error](err); ok && terr.Soft {
						return
					}
					t.Errorf("README.md line %d: %v", line, err)
				},
			}
			_, _ = conf.Check("readme", fset, []*ast.File{file}, nil)
			if t.Failed() {
				t.Logf("checked as:\n%s", src)
			}
		})
	}
}

// readmeSnippetFile wraps a snippet in a Go file that declares what the README
// leaves implicit.
func readmeSnippetFile(body string) string {
	imports := slices.Clone(readmeImports)
	for _, m := range readmeImport.FindAllStringSubmatch(body, -1) {
		imports = append(imports, m[1])
	}
	for _, m := range readmeImportSet.FindAllStringSubmatch(body, -1) {
		for _, q := range readmeQuoted.FindAllStringSubmatch(m[1], -1) {
			imports = append(imports, q[1])
		}
	}
	slices.Sort(imports)
	imports = slices.Compact(imports)

	body = readmeImport.ReplaceAllString(body, "")
	body = readmeImportSet.ReplaceAllString(body, "")
	if readmeField.MatchString(body) {
		body = "_ = memcache.Config{\n" + body + "}\n"
	}

	var src strings.Builder
	src.WriteString("package readme\n\nimport (\n")
	for _, path := range imports {
		fmt.Fprintf(&src, "\t%q\n", path)
	}
	src.WriteString(")\n" + readmeImplicit + "\nfunc _() {\n" + body + "}\n")
	return src.String()
}

// exportDataImporter imports packages from the export data the go command
// builds, so the check sees exactly the packages a build would.
func exportDataImporter(t *testing.T, fset *token.FileSet) types.Importer {
	t.Helper()
	args := append([]string{"list", "-export", "-deps", "-f", "{{.ImportPath}}={{.Export}}"}, readmeImports...)
	args = append(args, "github.com/pior/memcache/otelmemcache")
	out, err := exec.Command("go", args...).Output()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		t.Fatalf("go list: %v\n%s", err, exitErr.Stderr)
	}
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	exports := make(map[string]string)
	for line := range strings.Lines(string(out)) {
		path, file, _ := strings.Cut(strings.TrimSpace(line), "=")
		exports[path] = file
	}
	return importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		return os.Open(exports[path])
	})
}
