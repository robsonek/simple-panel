package scripts

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.yaml.in/yaml/v3"
)

// issueForm is what GitHub knows of a form for issues. It leaves one out without a word if something in it is wrong.
type issueForm struct {
	Name, Description string
	Labels            []string
	Body              []struct {
		Type, ID   string
		Attributes struct {
			Label, Description, Value, Render string
		}
		Validations struct{ Required bool }
	}
}

func decodeStrictly(t *testing.T, path string, into any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(into); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func TestIssueFormsAreShownByGitHub(t *testing.T) {
	const dir = "../.github/ISSUE_TEMPLATE/"
	paths, err := filepath.Glob(dir + "*.yml")
	if err != nil {
		t.Fatal(err)
	}
	paths = slices.DeleteFunc(paths, func(path string) bool { return filepath.Base(path) == "config.yml" })
	if len(paths) != 2 {
		t.Errorf("the forms are %q", paths)
	}
	for _, path := range paths {
		var form issueForm
		decodeStrictly(t, path, &form)
		if len(form.Name) < 4 || form.Description == "" {
			t.Errorf("%s has no name of at least four characters or no description", path)
		}
		ids := map[string]bool{}
		required := 0
		for i, field := range form.Body {
			switch field.Type {
			case "markdown":
				if field.Attributes.Value == "" {
					t.Errorf("%s: part %d has no text", path, i)
				}
				continue
			case "input", "textarea":
			default:
				t.Errorf("%s: part %d has the type %q", path, i, field.Type)
			}
			if field.Attributes.Label == "" || field.ID == "" || ids[field.ID] {
				t.Errorf("%s: the field %d has no label, or no ID of its own", path, i)
			}
			ids[field.ID] = true
			if field.Validations.Required {
				required++
			}
		}
		if required == 0 || required > 3 {
			t.Errorf("%s has %d fields that must be filled in", path, required)
		}
	}

	var config struct {
		Blank *bool `yaml:"blank_issues_enabled"`
		Links []struct {
			Name, URL, About string
		} `yaml:"contact_links"`
	}
	decodeStrictly(t, dir+"config.yml", &config)
	if config.Blank == nil || len(config.Links) != 2 {
		t.Errorf("config.yml has %+v", config)
	}
	for _, link := range config.Links {
		if link.Name == "" || link.URL == "" || link.About == "" {
			t.Errorf("config.yml: the link %+v is not complete", link)
		}
	}
}
