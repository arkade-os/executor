// Package templates embeds the default templates and the artifacts they reference.
package templates

import (
	"embed"
	"io/fs"
	"maps"
	"path"
)

//go:embed *.json artifacts/*.json compiler-0.2/*.json compiler-0.2/artifacts/*.json
//go:embed emulator/*.json emulator/artifacts/*.json
var files embed.FS

// Artifacts and Templates are the defaults a daemon registers, which arkd emulates.
var Artifacts, Templates = documents("artifacts/*.json"), documents("*.json")

// Compiler02Artifacts and Compiler02Templates are the defaults of arkadec 0.2. A daemon registers
// them too: wallets delegate under their ids.
var (
	Compiler02Artifacts = documents("compiler-0.2/artifacts/*.json")
	Compiler02Templates = documents("compiler-0.2/*.json")
)

// EmulatorArtifacts and EmulatorTemplates are the defaults of the retired standalone emulator. No
// daemon registers them: the instances that did keep serving them while arkd's signer holds the
// emulator's key among its deprecated ones.
var (
	EmulatorArtifacts = documents("emulator/artifacts/*.json")
	EmulatorTemplates = documents("emulator/*.json")
)

// Registered returns the artifacts and the templates a daemon registers at startup, those of
// arkadec 0.2 named after their folder.
func Registered() (artifacts, templates map[string][]byte) {
	artifacts, templates = maps.Clone(Artifacts), maps.Clone(Templates)
	for name, doc := range Compiler02Artifacts {
		artifacts["compiler-0.2/"+name] = doc
	}
	for name, doc := range Compiler02Templates {
		templates["compiler-0.2/"+name] = doc
	}
	return artifacts, templates
}

func documents(pattern string) map[string][]byte {
	names, _ := fs.Glob(files, pattern)
	docs := map[string][]byte{}
	for _, name := range names {
		docs[path.Base(name)], _ = files.ReadFile(name)
	}
	return docs
}
