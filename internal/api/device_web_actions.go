package api

type DeviceKeyRequest struct {
	Key       string   `json:"key"`
	Modifiers []string `json:"modifiers,omitempty"`
}

type DeviceScrollRequest struct {
	X           *int   `json:"x,omitempty"`
	Y           *int   `json:"y,omitempty"`
	DX          int    `json:"dx"`
	DY          int    `json:"dy"`
	Target      string `json:"target,omitempty"`
	ScreenToken string `json:"screen_token,omitempty"`
}

type DeviceSelectRequest struct {
	X           *int   `json:"x,omitempty"`
	Y           *int   `json:"y,omitempty"`
	OptionLabel string `json:"option_label"`
	ScreenToken string `json:"screen_token,omitempty"`
}

// DeviceUploadFileMaxBytes bounds one file handed to a Web page's file input.
// It matches the backend and worker bound for one upload_file request.
const DeviceUploadFileMaxBytes = 10 * 1024 * 1024

type DeviceUploadFile struct {
	Name          string `json:"name"`
	MediaType     string `json:"media_type"`
	ContentBase64 string `json:"content_base64"`
}

type DeviceUploadFileRequest struct {
	X           *int             `json:"x"`
	Y           *int             `json:"y"`
	ScreenToken string           `json:"screen_token,omitempty"`
	File        DeviceUploadFile `json:"file"`
}
