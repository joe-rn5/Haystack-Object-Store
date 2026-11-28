module haystack

go 1.22.2

require (
	github.com/HugoSmits86/nativewebp v1.3.0
	golang.org/x/image v0.24.0
)

// golang.org/x/image is only mirrored on GitHub here; the vendor/ folder makes builds work offline.
replace golang.org/x/image => github.com/golang/image v0.24.0
