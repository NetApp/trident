package fcp

// Service in other packages can fake it in their tests. It must not be used in production code.
func NewPathForTest(host, target int) Path { return Path{host: host, target: target} }
