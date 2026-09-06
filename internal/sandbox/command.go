package sandbox

import "strings"

// CommandBuilder converts an executable and arguments into a backend-neutral command.
type CommandBuilder struct {
	Program string
	Args    []string
	Dir     string
	Env     []string
	Limits  Limits
}

func (b CommandBuilder) Build() Command {
	return Command{Program: b.Program, Args: append([]string(nil), b.Args...), Dir: b.Dir, Env: append([]string(nil), b.Env...), Limits: b.Limits}
}

func ShellCommand(command, dir string, limits Limits) Command {
	parts := strings.Fields(command)
	if len(parts) == 0 {
		return Command{Dir: dir, Limits: limits}
	}
	return Command{Program: parts[0], Args: parts[1:], Dir: dir, Limits: limits}
}
