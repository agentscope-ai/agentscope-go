// Package videogen provides text-to-video and image-to-video generation
// model clients.
//
// The DashScope backend submits an asynchronous synthesis task and polls it
// to completion. The endpoint contract is documented on the client.
// Live-provider testing has NOT been performed; tests exercise httptest-mocked
// HTTP boundaries only.
package videogen

import "context"

// Request describes one video generation call.
type Request struct {
	Prompt   string // required text prompt
	ImageURL string // optional first-frame image for image-to-video
	Size     string // "width*height", default "1920*1080"
	Duration int    // seconds; 0 uses the provider default (5)
}

// Response holds the result of a generation call.
type Response struct {
	VideoURL  string
	TaskID    string
	MediaType string // e.g. "video/mp4"
	Usage     *Usage
}

// Usage tracks resource consumption for a generation call.
type Usage struct {
	VideoCount    int
	VideoDuration int // seconds
}

// Model abstracts a video generation engine.
type Model interface {
	Generate(ctx context.Context, req Request) (*Response, error)
	ModelName() string
}
