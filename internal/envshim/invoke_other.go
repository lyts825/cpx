//go:build !unix

package envshim

func invoke(file string, args, env []string) int { return child(file, args, env) }
