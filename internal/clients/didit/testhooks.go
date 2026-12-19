package didit

// SetBaseURLForTest points a client at a fake API server.
func SetBaseURLForTest(c *Client, baseURL string) { c.baseURL = baseURL }
