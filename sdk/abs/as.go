package abs

import (
	"errors"

	"github.com/katbyte/pandorest/client"
)

// As is a client for the same server that sends another account's key, for a call only that account can make, such as writing its listening progress.
// It shares this client's connection, retries and logging, and keeps that key out of its errors as this one keeps its own. This file is written by
// hand.
func (c Client) As(apiKey string) (*Client, error) {
	if apiKey == "" {
		return nil, errors.New("API key is required")
	}

	return &Client{Client: c.Client.As(client.Bearer(apiKey))}, nil
}
