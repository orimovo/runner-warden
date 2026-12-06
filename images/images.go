// Package images holds the runner image files shipped inside the binary.
package images

import _ "embed"

// ExampleDockerfile is images/example/Dockerfile: a commented starting point
// for a runner image of your own, which setup can write beside the config.
//
//go:embed example/Dockerfile
var ExampleDockerfile string
