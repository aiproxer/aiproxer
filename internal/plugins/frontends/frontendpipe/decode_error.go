package frontendpipe

// DecodeFieldError is a client-visible semantic decode error. Its message must not include input values.
type DecodeFieldError string

func (err DecodeFieldError) Error() string { return string(err) }
