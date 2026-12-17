// Package applog is the process's one logger: JSON lines on stdout, with control characters in merchant and node text
// escaped, each value cut to the 8 KiB it may take of a line and each line kept within 16 KiB.
package applog
