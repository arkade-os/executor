package arkclient

import "time"

type Option func(*grpcClient)

// WithInfoMaxAge defaults to 24 hours.
func WithInfoMaxAge(maxAge time.Duration) Option {
	return func(c *grpcClient) {
		c.infoMaxAge = maxAge
	}
}
