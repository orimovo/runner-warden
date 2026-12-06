//go:build windows

package config

import "io/fs"

func fileUID(fs.FileInfo) int { return -1 }
