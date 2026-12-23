package model

import (
	"fmt"
	"strings"
)

// ServedModel says which model a local server was actually serving: the
// name in a request says little there, because a single-model server
// ignores it and one alias can stand for several files.
//
// It has no field for the directory of the model file. Only the base name
// is ever kept.
type ServedModel struct {
	ServedName string `json:"served_name"`         // the server's name for the model
	FileBase   string `json:"file_base"`           // base name of the model file
	FileSize   *int64 `json:"file_size,omitempty"` // bytes; nil while unknown
	NParams    *int64 `json:"n_params,omitempty"`  // parameter count; nil while unknown
	Build      string `json:"build"`               // the server build
	// ChatTemplateSHA256 is the SHA-256 of the chat template, in hex.
	ChatTemplateSHA256 string `json:"chat_template_sha256"`
	// GGUFSHA256 is the SHA-256 of the model file, in hex, or empty when
	// the file is not hashed.
	GGUFSHA256 string `json:"gguf_sha256,omitempty"`
}

func sameCount(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Equal reports whether two identities agree in every part.
func (s ServedModel) Equal(o ServedModel) bool {
	return s.ServedName == o.ServedName && s.FileBase == o.FileBase && sameCount(s.FileSize, o.FileSize) && sameCount(s.NParams, o.NParams) &&
		s.Build == o.Build && s.ChatTemplateSHA256 == o.ChatTemplateSHA256 && s.GGUFSHA256 == o.GGUFSHA256
}

// IsSHA256 reports whether s has the form of a SHA-256 in hex.
func IsSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

// Matches reports whether the identity is the one an expectation names:
// its served name, the base name of its model file, or the SHA-256 of
// that file. An identity whose file was not hashed matches no hash.
func (s ServedModel) Matches(expect string) bool {
	switch {
	case expect == "":
		return false
	case IsSHA256(expect):
		return s.GGUFSHA256 != "" && strings.EqualFold(expect, s.GGUFSHA256)
	}
	return expect == s.ServedName || expect == s.FileBase
}

// String is the identity on one line: name, file, size and build.
func (s ServedModel) String() string {
	parts := []string{}
	if s.FileBase != "" {
		parts = append(parts, s.FileBase)
	}
	if s.FileSize != nil {
		parts = append(parts, fmt.Sprintf("%.1f GB", float64(*s.FileSize)/1e9))
	}
	if s.Build != "" {
		parts = append(parts, "build "+s.Build)
	}
	if s.GGUFSHA256 != "" {
		parts = append(parts, "sha256 "+s.GGUFSHA256[:min(12, len(s.GGUFSHA256))])
	}
	name := s.ServedName
	if name == "" {
		name = "(unnamed)"
	}
	if len(parts) == 0 {
		return name
	}
	return name + " (" + strings.Join(parts, ", ") + ")"
}
