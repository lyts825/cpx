package cli

import (
	"fmt"
	"io"
	"strings"
)

func completionCommand(args []string, out io.Writer) error {
	if len(args) != 1 {
		return usageError("用法  cpx generate-shell-completion <powershell|bash|zsh|fish>")
	}
	switch strings.ToLower(args[0]) {
	case "powershell", "pwsh":
		return writePowerShellCompletion(out)
	case "bash":
		return writeBashCompletion(out)
	case "zsh":
		return writeZshCompletion(out)
	case "fish":
		return writeFishCompletion(out)
	default:
		return withHint(
			usageError("不支持的 Shell 类型 %q", args[0]),
			"支持的值：powershell、bash、zsh、fish",
		)
	}
}

func commandOptionList(cmd command) []string {
	var opts []string
	for key := range strings.FieldsSeq(cmd.flags) {
		opts = append(opts, "--"+key)
		if s := optionSpecs[key].short; s != 0 {
			opts = append(opts, "-"+string(s))
		}
	}
	opts = append(opts, "-h", "--help", "--color", "--diagnostic-format")
	return opts
}

func writePowerShellCompletion(w io.Writer) error {
	var b strings.Builder
	b.WriteString("# cpx PowerShell completion\n")
	b.WriteString("Register-ArgumentCompleter -Native -CommandName cpx -ScriptBlock {\n")
	b.WriteString("    param($wordToComplete, $commandAst, $cursorPosition)\n")
	b.WriteString("    $tokens = $commandAst.CommandElements | ForEach-Object { $_.Extent.Text }\n")
	b.WriteString("    $topCommands = @(\n")
	for _, cmd := range commands {
		fmt.Fprintf(&b, "        @{ Name = %q; Desc = %q }\n", cmd.name, cmd.description)
	}
	b.WriteString("    )\n")
	b.WriteString("    $subcommands = @{\n")
	for _, cmd := range commands {
		if len(cmd.subcommands) == 0 {
			continue
		}
		var names []string
		for _, sub := range cmd.subcommands {
			names = append(names, fmt.Sprintf("%q", sub.name))
		}
		fmt.Fprintf(&b, "        %q = @(%s)\n", cmd.name, strings.Join(names, ", "))
	}
	b.WriteString("    }\n")
	b.WriteString("    $flags = @{\n")
	for _, cmd := range commands {
		if len(cmd.subcommands) != 0 {
			for _, sub := range cmd.subcommands {
				opts := commandOptionList(sub)
				quoted := make([]string, len(opts))
				for i, o := range opts {
					quoted[i] = fmt.Sprintf("%q", o)
				}
				fmt.Fprintf(&b, "        %q = @(%s)\n", cmd.name+" "+sub.name, strings.Join(quoted, ", "))
			}
			continue
		}
		opts := commandOptionList(cmd)
		quoted := make([]string, len(opts))
		for i, o := range opts {
			quoted[i] = fmt.Sprintf("%q", o)
		}
		fmt.Fprintf(&b, "        %q = @(%s)\n", cmd.name, strings.Join(quoted, ", "))
	}
	b.WriteString("    }\n")
	b.WriteString(`    if ($tokens.Count -le 1 -or ($tokens.Count -eq 2 -and $wordToComplete -ne '')) {
        $topCommands | Where-Object { $_.Name -like "$wordToComplete*" } | ForEach-Object {
            [System.Management.Automation.CompletionResult]::new($_.Name, $_.Name, 'ParameterValue', $_.Desc)
        }
        return
    }
    $cmd = $tokens[1]
    if ($subcommands.ContainsKey($cmd) -and ($tokens.Count -eq 2 -or ($tokens.Count -eq 3 -and $wordToComplete -ne '' -and -not $wordToComplete.StartsWith('-')))) {
        $subcommands[$cmd] | Where-Object { $_ -like "$wordToComplete*" } | ForEach-Object {
            [System.Management.Automation.CompletionResult]::new($_, $_, 'ParameterValue', $_)
        }
        return
    }
    $key = $cmd
    if ($subcommands.ContainsKey($cmd) -and $tokens.Count -ge 3) {
        $key = "$cmd $($tokens[2])"
    }
    if ($flags.ContainsKey($key) -and $wordToComplete.StartsWith('-')) {
        $flags[$key] | Where-Object { $_ -like "$wordToComplete*" } | ForEach-Object {
            [System.Management.Automation.CompletionResult]::new($_, $_, 'ParameterName', $_)
        }
    }
}
`)
	_, err := io.WriteString(w, b.String())
	return err
}

func writeBashCompletion(w io.Writer) error {
	var b strings.Builder
	var topNames []string
	for _, cmd := range commands {
		topNames = append(topNames, cmd.name)
	}
	b.WriteString("# cpx Bash completion\n")
	b.WriteString("_cpx_completions() {\n")
	b.WriteString("    local cur prev cmd sub\n")
	b.WriteString("    cur=\"${COMP_WORDS[COMP_CWORD]}\"\n")
	b.WriteString("    cmd=\"${COMP_WORDS[1]}\"\n")
	b.WriteString("    sub=\"${COMP_WORDS[2]}\"\n")
	b.WriteString("    if [[ $COMP_CWORD -eq 1 ]]; then\n")
	fmt.Fprintf(&b, "        COMPREPLY=($(compgen -W \"%s -h --help -V --version --licenses --color --diagnostic-format\" -- \"$cur\"))\n", strings.Join(topNames, " "))
	b.WriteString("        return 0\n    fi\n")
	b.WriteString("    case \"$cmd\" in\n")
	for _, cmd := range commands {
		if len(cmd.subcommands) != 0 {
			var subs []string
			for _, sub := range cmd.subcommands {
				subs = append(subs, sub.name)
			}
			fmt.Fprintf(&b, "        %s)\n", cmd.name)
			b.WriteString("            if [[ $COMP_CWORD -eq 2 ]]; then\n")
			fmt.Fprintf(&b, "                COMPREPLY=($(compgen -W \"%s -h --help\" -- \"$cur\"))\n", strings.Join(subs, " "))
			b.WriteString("                return 0\n            fi\n")
			b.WriteString("            case \"$sub\" in\n")
			for _, sub := range cmd.subcommands {
				fmt.Fprintf(&b, "                %s) COMPREPLY=($(compgen -W \"%s\" -- \"$cur\")) ;;\n", sub.name, strings.Join(commandOptionList(sub), " "))
			}
			b.WriteString("            esac ;;\n")
			continue
		}
		fmt.Fprintf(&b, "        %s) COMPREPLY=($(compgen -W \"%s\" -- \"$cur\")) ;;\n", cmd.name, strings.Join(commandOptionList(cmd), " "))
	}
	b.WriteString("    esac\n}\ncomplete -F _cpx_completions -o default cpx\n")
	_, err := io.WriteString(w, b.String())
	return err
}

func writeZshCompletion(w io.Writer) error {
	var b strings.Builder
	b.WriteString("#compdef cpx\n\n_cpx() {\n")
	b.WriteString("    local -a commands\n    commands=(\n")
	for _, cmd := range commands {
		fmt.Fprintf(&b, "        '%s:%s'\n", cmd.name, strings.ReplaceAll(cmd.description, "'", "''"))
	}
	b.WriteString("    )\n")
	b.WriteString("    local state\n")
	b.WriteString("    _arguments -C '-h' '--help' '-V' '--version' '--licenses' '--color:mode:(auto always never)' '--diagnostic-format:format:(json)' '1:command:->cmd' '*::arg:->args'\n")
	b.WriteString("    case $state in\n")
	b.WriteString("        cmd) _describe 'command' commands ;;\n")
	b.WriteString("        args)\n            case $words[1] in\n")
	for _, cmd := range commands {
		if len(cmd.subcommands) != 0 {
			var subs []string
			for _, sub := range cmd.subcommands {
				subs = append(subs, fmt.Sprintf("'%s:%s'", sub.name, strings.ReplaceAll(sub.description, "'", "''")))
			}
			fmt.Fprintf(&b, "                %s)\n", cmd.name)
			fmt.Fprintf(&b, "                    local -a sub; sub=(%s)\n", strings.Join(subs, " "))
			b.WriteString("                    _arguments -C '1:subcommand:->subcmd' '*::arg:->subargs'\n")
			b.WriteString("                    case $state in\n")
			b.WriteString("                        subcmd) _describe 'subcommand' sub ;;\n")
			b.WriteString("                        subargs) case $words[1] in\n")
			for _, sub := range cmd.subcommands {
				fmt.Fprintf(&b, "                            %s) %s ;;\n", sub.name, zshArguments(sub))
			}
			b.WriteString("                        esac ;;\n                    esac ;;\n")
			continue
		}
		fmt.Fprintf(&b, "                %s) %s ;;\n", cmd.name, zshArguments(cmd))
	}
	b.WriteString("            esac ;;\n    esac\n}\n_cpx \"$@\"\n")
	_, err := io.WriteString(w, b.String())
	return err
}

func zshArguments(cmd command) string {
	var options strings.Builder
	options.WriteString("_arguments '-h' '--help'")
	for key := range strings.FieldsSeq(cmd.flags) {
		spec := optionSpecs[key]
		value := ""
		if spec.value != "" && !(key == "script" && cmd.name == "init") {
			value = ":value:"
		}
		fmt.Fprintf(&options, " '--%s%s'", key, value)
		if spec.short != 0 {
			fmt.Fprintf(&options, " '-%c%s'", spec.short, value)
		}
	}
	options.WriteString(" '*:file:_files'")
	return options.String()
}

func writeFishCompletion(w io.Writer) error {
	var b strings.Builder
	b.WriteString("# cpx Fish completion\n")
	b.WriteString("complete -c cpx -s h -l help\n")
	b.WriteString("complete -c cpx -n '__fish_use_subcommand' -s V -l version\n")
	b.WriteString("complete -c cpx -n '__fish_use_subcommand' -l licenses\n")
	b.WriteString("complete -c cpx -l color -r -a 'auto always never'\n")
	b.WriteString("complete -c cpx -l diagnostic-format -r -a json\n")
	for _, cmd := range commands {
		fmt.Fprintf(&b, "complete -c cpx -n '__fish_use_subcommand' -a %s -d %q\n", cmd.name, cmd.description)
		if len(cmd.subcommands) != 0 {
			for _, sub := range cmd.subcommands {
				fmt.Fprintf(&b, "complete -c cpx -n '__fish_seen_subcommand_from %s; and not __fish_seen_subcommand_from %s' -a %s -d %q\n",
					cmd.name, strings.Join(subcommandNames(cmd), " "), sub.name, sub.description)
				for key := range strings.FieldsSeq(sub.flags) {
					spec := optionSpecs[key]
					short := ""
					if spec.short != 0 {
						short = fmt.Sprintf(" -s %c", spec.short)
					}
					if spec.value != "" {
						short += " -r"
					}
					fmt.Fprintf(&b, "complete -c cpx -n '__fish_seen_subcommand_from %s; and __fish_seen_subcommand_from %s'%s -l %s -d %q\n",
						cmd.name, sub.name, short, key, spec.description)
				}
			}
			continue
		}
		for key := range strings.FieldsSeq(cmd.flags) {
			spec := optionSpecs[key]
			short := ""
			if spec.short != 0 {
				short = fmt.Sprintf(" -s %c", spec.short)
			}
			if spec.value != "" && !(key == "script" && cmd.name == "init") {
				short += " -r"
			}
			fmt.Fprintf(&b, "complete -c cpx -n '__fish_seen_subcommand_from %s'%s -l %s -d %q\n",
				cmd.name, short, key, spec.description)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func subcommandNames(cmd command) []string {
	names := make([]string, len(cmd.subcommands))
	for i, sub := range cmd.subcommands {
		names[i] = sub.name
	}
	return names
}
