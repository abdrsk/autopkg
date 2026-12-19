package main

import _ "embed"

// defaultConfigText is the documented default configuration. It is the same
// file install.sh puts in /etc/autopkg/config.toml; a test keeps it identical
// to the built-in defaults.
//
//go:embed packaging/config.default.toml
var defaultConfigText string
