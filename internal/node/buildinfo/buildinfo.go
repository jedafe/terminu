// Build version facts for the node binary. Version is injected at build
// time; the generation-key machinery hashes the exact executable bytes
// independently, so this string is diagnostic/build identity only.
package buildinfo

// Version is the build version stamped by the release build.
var Version = "dev"
