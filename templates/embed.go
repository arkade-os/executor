// Package templates embeds the default templates and the artifacts they reference.
package templates

import (
	"embed"
	"io/fs"
	"path"
)

//go:embed *.json artifacts/*.json emulator/*.json emulator/artifacts/*.json
var files embed.FS

// Artifacts and Templates are the defaults a daemon registers, which arkd emulates.
var Artifacts, Templates = documents("artifacts/*.json"), documents("*.json")

// EmulatorArtifacts and EmulatorTemplates are the defaults of the retired standalone emulator. No
// daemon registers them: the instances that did keep serving them while arkd's signer holds the
// emulator's key among its deprecated ones.
var (
	EmulatorArtifacts = documents("emulator/artifacts/*.json")
	EmulatorTemplates = documents("emulator/*.json")
)

func documents(pattern string) map[string][]byte {
	names, _ := fs.Glob(files, pattern)
	docs := map[string][]byte{}
	for _, name := range names {
		docs[path.Base(name)], _ = files.ReadFile(name)
	}
	return docs
}
