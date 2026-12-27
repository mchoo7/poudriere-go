package config

// Colors is empty when either output stream is redirected and the user
// has not requested forced color. Each invocation has its own palette.
type Colors struct {
	Reset, Error, Warn, Dry, Port, Success, Fail, Ignore, Skip, Fetched, Phase string
}
