package manifest

import (
	"encoding/xml"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// CopyFile declares a file copy from a project into the workspace root.
type CopyFile struct {
	Src  string `xml:"src,attr"`
	Dest string `xml:"dest,attr"`
}

// LinkFile declares a symlink from a project into the workspace root.
type LinkFile struct {
	Src  string `xml:"src,attr"`
	Dest string `xml:"dest,attr"`
}

// Remote represents a manifest <remote> definition.
type Remote struct {
	Name     string `xml:"name,attr"`
	Fetch    string `xml:"fetch,attr"`
	Revision string `xml:"revision,attr"`
}

// Default represents a manifest <default> element.
type Default struct {
	Remote     string `xml:"remote,attr"`
	Revision   string `xml:"revision,attr"`
	SyncC      string `xml:"sync-c,attr"`
	CloneDepth string `xml:"clone-depth,attr"`
}

// Project is a resolved project entry ready to sync.
type Project struct {
	Name       string
	Path       string
	RemoteName string
	RemoteURL  string
	Revision   string
	CloneDepth int
	SyncC      bool
	Groups     string
	CopyFiles  []CopyFile
	LinkFiles  []LinkFile
}

// Manifest is the resolved set of remotes and projects.
type Manifest struct {
	Remotes  map[string]Remote
	Default  Default
	Projects []Project
}

type xmlManifest struct {
	Remotes  []Remote    `xml:"remote"`
	Defaults []Default   `xml:"default"`
	Projects []xmlProj   `xml:"project"`
	Removes  []xmlRemove `xml:"remove-project"`
	Includes []xmlInc    `xml:"include"`
}

type xmlProj struct {
	Name       string     `xml:"name,attr"`
	Path       string     `xml:"path,attr"`
	Remote     string     `xml:"remote,attr"`
	Revision   string     `xml:"revision,attr"`
	CloneDepth string     `xml:"clone-depth,attr"`
	SyncC      string     `xml:"sync-c,attr"`
	Groups     string     `xml:"groups,attr"`
	CopyFiles  []CopyFile `xml:"copyfile"`
	LinkFiles  []LinkFile `xml:"linkfile"`
}

type xmlRemove struct {
	Name string `xml:"name,attr"`
	Path string `xml:"path,attr"`
}

type xmlInc struct {
	Name string `xml:"name,attr"`
}

// ParseFile loads a manifest XML file and resolves all <include> and
// <remove-project> directives recursively.
func ParseFile(path string) (*Manifest, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	baseDir := filepath.Dir(absPath)

	m := &Manifest{
		Remotes: make(map[string]Remote),
	}
	var rawProjects []xmlProj
	removesByName := make(map[string]bool)
	removesByPath := make(map[string]bool)
	visited := make(map[string]bool)

	var walk func(file string) error
	walk = func(file string) error {
		clean, err := filepath.Abs(file)
		if err != nil {
			return err
		}
		if visited[clean] {
			return fmt.Errorf("manifest include cycle detected: %s", clean)
		}
		visited[clean] = true

		data, err := os.ReadFile(clean)
		if err != nil {
			return fmt.Errorf("read manifest %s: %w", clean, err)
		}

		// Parse in document order so <include> interleaved with <remove-project>
		// behaves predictably.
		dec := xml.NewDecoder(strings.NewReader(string(data)))
		for {
			tok, err := dec.Token()
			if err != nil {
				if err.Error() == "EOF" {
					break
				}
				return fmt.Errorf("parse manifest %s: %w", clean, err)
			}
			se, ok := tok.(xml.StartElement)
			if !ok {
				continue
			}
			switch se.Name.Local {
			case "remote":
				var r Remote
				if err := dec.DecodeElement(&r, &se); err != nil {
					return err
				}
				if r.Name != "" {
					m.Remotes[r.Name] = r
				}
			case "default":
				var d Default
				if err := dec.DecodeElement(&d, &se); err != nil {
					return err
				}
				if d.Remote != "" {
					m.Default.Remote = d.Remote
				}
				if d.Revision != "" {
					m.Default.Revision = d.Revision
				}
				if d.SyncC != "" {
					m.Default.SyncC = d.SyncC
				}
				if d.CloneDepth != "" {
					m.Default.CloneDepth = d.CloneDepth
				}
			case "project":
				var p xmlProj
				if err := dec.DecodeElement(&p, &se); err != nil {
					return err
				}
				rawProjects = append(rawProjects, p)
			case "remove-project":
				var r xmlRemove
				if err := dec.DecodeElement(&r, &se); err != nil {
					return err
				}
				if r.Name != "" {
					removesByName[r.Name] = true
					// Remove any previously declared matching projects so a
					// later re-declaration (override) stays intact.
					rawProjects = filterOut(rawProjects, r.Name, r.Path)
				}
				if r.Path != "" {
					removesByPath[r.Path] = true
					rawProjects = filterOut(rawProjects, r.Name, r.Path)
				}
			case "include":
				var inc xmlInc
				if err := dec.DecodeElement(&inc, &se); err != nil {
					return err
				}
				if inc.Name != "" {
					incPath := filepath.Join(baseDir, inc.Name)
					if err := walk(incPath); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}

	if err := walk(absPath); err != nil {
		return nil, err
	}

	// Keep lint quiet about unused xmlManifest helper struct if needed.
	_ = xmlManifest{}
	_ = removesByName
	_ = removesByPath

	for _, rp := range rawProjects {
		if rp.Name == "" {
			continue
		}
		pPath := rp.Path
		if pPath == "" {
			pPath = rp.Name
		}
		remName := rp.Remote
		if remName == "" {
			remName = m.Default.Remote
		}
		rem, ok := m.Remotes[remName]
		if !ok {
			return nil, fmt.Errorf("project %s references unknown remote %q", rp.Name, remName)
		}
		rev := rp.Revision
		if rev == "" {
			rev = rem.Revision
		}
		if rev == "" {
			rev = m.Default.Revision
		}
		depth := 0
		if dStr := rp.CloneDepth; dStr != "" {
			if d, err := strconv.Atoi(dStr); err == nil && d > 0 {
				depth = d
			}
		} else if dStr := m.Default.CloneDepth; dStr != "" {
			if d, err := strconv.Atoi(dStr); err == nil && d > 0 {
				depth = d
			}
		}
		syncC := rp.SyncC == "true" || (rp.SyncC == "" && m.Default.SyncC == "true")

		remoteURL := joinRemoteURL(rem.Fetch, rp.Name)
		m.Projects = append(m.Projects, Project{
			Name:       rp.Name,
			Path:       pPath,
			RemoteName: remName,
			RemoteURL:  remoteURL,
			Revision:   rev,
			CloneDepth: depth,
			SyncC:      syncC,
			Groups:     rp.Groups,
			CopyFiles:  rp.CopyFiles,
			LinkFiles:  rp.LinkFiles,
		})
	}

	return m, nil
}

func filterOut(projects []xmlProj, name, path string) []xmlProj {
	out := projects[:0]
	for _, p := range projects {
		pPath := p.Path
		if pPath == "" {
			pPath = p.Name
		}
		if name != "" && p.Name != name {
			out = append(out, p)
			continue
		}
		if path != "" && pPath != path {
			out = append(out, p)
			continue
		}
		if name == "" && path == "" {
			out = append(out, p)
		}
	}
	return out
}

func joinRemoteURL(fetch, name string) string {
	fetch = strings.TrimRight(fetch, "/")
	name = strings.TrimLeft(name, "/")
	if u, err := url.Parse(fetch); err == nil && u.Scheme != "" {
		return fetch + "/" + name
	}
	return fetch + "/" + name
}
