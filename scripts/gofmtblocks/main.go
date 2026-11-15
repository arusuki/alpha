// gofmtblocks expands packed statement blocks before gofumpt/goimports run.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"sort"
)

func main() {
	write := flag.Bool("w", false, "write expanded blocks instead of checking")
	flag.Parse()
	paths := flag.Args()
	if len(paths) == 0 {
		// Include new source files, but leave ignored caches and build outputs alone.
		output, err := exec.Command("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*.go").Output()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		for _, path := range bytes.Split(output, []byte{0}) {
			if len(path) != 0 {
				paths = append(paths, string(path))
			}
		}
	}
	status := 0
	for _, path := range paths {
		changed, err := process(path, *write)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
			os.Exit(2)
		}
		if changed {
			fmt.Println(path)
			if !*write {
				status = 1
			}
		}
	}
	if status != 0 {
		fmt.Fprintln(os.Stderr, "packed statement blocks found; run make fmt")
	}
	os.Exit(status)
}

func process(path string, write bool) (bool, error) {
	source, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, nil // A tracked file may have been deleted in the worktree.
	}
	if err != nil {
		return false, err
	}
	result, err := expand(source)
	if err != nil || bytes.Equal(source, result) {
		return false, err
	}
	if write {
		// WriteFile preserves the mode of an existing file.
		err = os.WriteFile(path, result, 0o644)
	}
	return true, err
}

func expand(source []byte) ([]byte, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", source, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	if ast.IsGenerated(file) {
		return source, nil
	}
	breaks := make(map[int]bool)
	separate := func(left, right token.Pos) {
		if fset.Position(left).Line == fset.Position(right).Line {
			breaks[fset.Position(right).Offset] = true
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		block, ok := node.(*ast.BlockStmt)
		if !ok || len(block.List) < 2 {
			return true
		}
		separate(block.Lbrace, block.List[0].Pos())
		for i := 1; i < len(block.List); i++ {
			separate(block.List[i-1].End(), block.List[i].Pos())
		}
		separate(block.List[len(block.List)-1].End(), block.Rbrace)
		return true
	})
	if len(breaks) == 0 {
		return source, nil
	}
	offsets := make([]int, 0, len(breaks))
	for offset := range breaks {
		offsets = append(offsets, offset)
	}
	sort.Ints(offsets)
	var expanded bytes.Buffer
	start := 0
	for _, offset := range offsets {
		expanded.Write(source[start:offset])
		expanded.WriteByte('\n')
		start = offset
	}
	expanded.Write(source[start:])
	return format.Source(expanded.Bytes())
}
