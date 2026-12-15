package server

// Tests never reach GitHub: a gh login's user lookup fails at once instead.
func init() { githubAPI = "http://127.0.0.1:1" }
