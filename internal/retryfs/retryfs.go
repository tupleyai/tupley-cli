// Package retryfs replaces and reads files that several processes use at the same
// time. Windows refuses to replace a file while anybody has it open, and to open one
// that is being replaced, so there both are tried again for a moment.
package retryfs
