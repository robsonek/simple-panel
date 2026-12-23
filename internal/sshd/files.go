package sshd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const mainFile = "/etc/ssh/sshd_config"

// Line is a line in the configuration of sshd.
type Line struct {
	File, Text string
	Keyword    string
	Args       []string
	Match      string // the line of the Match block it belongs to, or ""
}

// fieldsOf splits a line. A value may be quoted or follow a "=".
func fieldsOf(line string) []string {
	return strings.Fields(strings.NewReplacer("=", " ", `"`, " ").Replace(line))
}

// Parse splits a file into its lines, without comments.
func Parse(file, text string) []Line {
	var lines []Line
	match := ""
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		fields := fieldsOf(line)
		if len(fields) == 0 || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.EqualFold(fields[0], "Match") {
			match = line
		}
		lines = append(lines, Line{File: file, Text: line, Keyword: fields[0], Args: fields[1:], Match: match})
	}
	return lines
}

// Lines returns the configuration of sshd with all files that it includes, in
// the order in which sshd reads them. root is the directory that stands for /,
// which only differs in tests.
func Lines(root string) ([]Line, error) {
	var lines []Line
	var read func(file, match string, depth int) error
	read = func(file, match string, depth int) error {
		if depth > 16 { // as in sshd
			return errors.New("the files of the SSH server include each other")
		}
		data, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			return err
		}
		for _, line := range Parse(file, string(data)) {
			if line.Match == "" {
				line.Match = match // of the file that includes this one
			}
			lines = append(lines, line)
			if !strings.EqualFold(line.Keyword, "Include") {
				continue
			}
			for _, pattern := range line.Args {
				if !filepath.IsAbs(pattern) {
					pattern = filepath.Join("/etc/ssh", pattern)
				}
				files, err := filepath.Glob(filepath.Join(root, pattern))
				if err != nil {
					return err
				}
				for _, file := range files {
					if err := read(strings.TrimPrefix(file, root), line.Match, depth+1); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	err := read(mainFile, "", 0)
	return lines, err
}
