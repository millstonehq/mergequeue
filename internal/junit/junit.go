// Package junit reads results from JUnit testsuite and testsuites reports.
package junit

import (
	"encoding/xml"
	"fmt"
	"io"
	"strings"
)

type Convention string

const (
	Classname Convention = "classname" // classname::name, or name when classname is empty
	File      Convention = "file"      // file::name, or name when file is empty
	ID        Convention = "id"        // use the case's explicit id
)

type Result string

const (
	Pass Result = "pass"
	Fail Result = "fail"
	Skip Result = "skip"
)

type testcase struct {
	Name    string    `xml:"name,attr"`
	Class   string    `xml:"classname,attr"`
	File    string    `xml:"file,attr"`
	ID      string    `xml:"id,attr"`
	Failure *struct{} `xml:"failure"`
	Error   *struct{} `xml:"error"`
	Skipped *struct{} `xml:"skipped"`
}

func (c Convention) Valid() bool { return c == "" || c == Classname || c == File || c == ID }

// Parse merges repeated ids using fail, pass, skip precedence.
func Parse(r io.Reader, c Convention, results map[string]Result) error {
	if !c.Valid() {
		return fmt.Errorf("unknown test id convention")
	}
	d := xml.NewDecoder(r)
	root := false
	depth := 0
	for {
		token, err := d.Token()
		if err == io.EOF {
			if !root {
				return fmt.Errorf("empty JUnit report")
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("invalid JUnit XML at byte %d", d.InputOffset())
		}
		switch element := token.(type) {
		case xml.EndElement:
			depth--
		case xml.StartElement:
			if depth == 0 {
				if root || (element.Name.Local != "testsuite" && element.Name.Local != "testsuites") {
					return fmt.Errorf("expected a single JUnit testsuite or testsuites root")
				}
				root = true
			}
			if element.Name.Local != "testcase" {
				depth++
				continue
			}
			var test testcase
			if err := d.DecodeElement(&test, &element); err != nil {
				return fmt.Errorf("invalid JUnit test case at byte %d", d.InputOffset())
			}
			id, prefix := test.Name, test.Class
			switch c {
			case File:
				prefix = test.File
			case ID:
				id, prefix = test.ID, ""
			}
			if id == "" {
				return fmt.Errorf("JUnit test case lacks its identifying attribute")
			}
			if prefix != "" {
				id = prefix + "::" + id
			}
			result := Pass
			if test.Failure != nil || test.Error != nil {
				result = Fail
			} else if test.Skipped != nil {
				result = Skip
			}
			if old := results[id]; old != Fail && (old != Pass || result == Fail) {
				results[id] = result
			}
		}
	}
}

// SafeID checks the line-oriented rerun format and the log scrubber's credential pattern.
func SafeID(id string) bool {
	if id == "" || strings.ContainsAny(id, "\r\n\x00") {
		return false
	}
	_, tail, hasColon := strings.Cut(id, ":")
	return !hasColon || !strings.Contains(tail, "@")
}
