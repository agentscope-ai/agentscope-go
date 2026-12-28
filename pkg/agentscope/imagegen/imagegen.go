// Package imagegen provides text-to-image generation model clients.
//
// The DashScope backend submits an asynchronous synthesis task and polls it
// to completion. The endpoint contract is documented on the client.
// Live-provider testing has NOT been performed; tests exercise httptest-mocked
// HTTP boundaries only.
package imagegen

import "context"

// Request describes one image generation call.
type Request struct {
	Prompt         string // required text prompt
	NegativePrompt string // optional content to avoid
	Size           string // "width*height", default "1024*1024"
	Count          int    // number of images, 1-4; 0 uses 1
}

// Image is one generated image, referenced by URL or base64 payload.
type Image struct {
	URL       string
	Base64    string
	MediaType string // e.g. "image/png"
}

// Response holds the result of a generation call.
type Response struct {
	Images []Image
	TaskID string
	Usage  *Usage
}

// Usage tracks resource consumption for a generation call.
type Usage struct {
	ImageCount int
}

// Model abstracts an image generation engine.
type Model interface {
	Generate(ctx context.Context, req Request) (*Response, error)
	ModelName() string
}
