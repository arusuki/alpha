// Package buildinfo reports the version embedded in a built executable.
package buildinfo

import (
	"errors"
	"flag"
	"fmt"
	"runtime"
	"runtime/debug"
)

// Release builds set these values with -ldflags -X.
var (
	Version  = "dev"
	Revision string
)

func String(name string) string {
	revision, dirty := Revision, false
	if info, ok := debug.ReadBuildInfo(); ok && revision == "" {
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				revision = setting.Value
			case "vcs.modified":
				dirty = setting.Value == "true"
			}
		}
	}
	if len(revision) > 12 {
		revision = revision[:12]
	}
	if dirty && revision != "" {
		revision += "+dirty"
	}
	if revision != "" {
		revision = "commit " + revision + ", "
	}
	return fmt.Sprintf("%s %s (%s%s, %s/%s)", name, Version, revision, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}

// ParseFlags handles help and version requests for commands without positional arguments.
func ParseFlags(flags *flag.FlagSet, args []string) (run bool, err error) {
	version := flags.Bool("version", false, "显示版本并退出")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return false, nil
		}
		return false, err
	}
	if flags.NArg() != 0 {
		return false, fmt.Errorf("unexpected arguments: %v", flags.Args())
	}
	if *version {
		fmt.Fprintln(flags.Output(), String(flags.Name()))
		return false, nil
	}
	return true, nil
}
