package sandbox

// ArgumentCommand constructs a command from a fixed executable and argument
// array. It deliberately does not accept a shell command string.
func ArgumentCommand(program string, args []string, dir string, limits Limits) Command {
	return Command{Program: program, Args: append([]string(nil), args...), Dir: dir, Limits: limits}
}
