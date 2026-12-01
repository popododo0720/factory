// Command cp copies one file: cp SOURCE TARGET. It is the runner image's
// cp (build/runner.Dockerfile), the one command compute.BuildPod's init
// container runs there, and it can do nothing else: a multi-call binary
// such as busybox under the name cp is also a shell and a downloader for
// anyone who starts it under another name (review #99 r1).
//
// As cp(1) without flags: TARGET is made with SOURCE's permission bits
// (less the umask), or truncated and rewritten if it exists. The data is
// synced before it exits 0.
package main

import (
	"fmt"
	"io"
	"os"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: cp SOURCE TARGET")
		os.Exit(2)
	}
	if err := copyFile(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "cp:", err)
		os.Exit(1)
	}
}

func copyFile(source, target string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s: not a regular file", source)
	}
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
