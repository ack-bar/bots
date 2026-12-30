package wire

import _ "embed"

// Spec is the description of the format, for whoever writes their own client.
//
//go:embed SPEC.md
var Spec string

// Vectors are the examples that a client can check itself against.
//
//go:embed testdata/vectors.json
var Vectors []byte
