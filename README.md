# Mobailmux

Mobailmux is a small wrapper around tmux that gives ten persistent terminals, named `a` to `j`, for coding agents and ordinary shell work.

A terminal is a plain shell. Mobailmux never types a command, starts a program or restarts a process for you. Its settings are one plain text file.


## Layout

- `commands/bin/mbx`: The `mbx` command (Bash).
- `commands/install.sh`: Installs `mbx` into `~/.local/bin`.
- `scripts/install-git-hooks.sh`, `.githooks/pre-commit`: The repository's pre-commit check.
- `skills/mobailmux/SKILL.md`: The skill that teaches an agent to read the other terminals.
- `tests/test_mbx_cli.py`: Tests for `mbx`, including a run in an isolated tmux server.
- `docs/`: [Usage](docs/usage.md), [status and activity](docs/status.md), [settings](docs/settings.md), [agents](docs/agents.md).


## Status

| Check                                              | Linux | macOS |
|----------------------------------------------------|-------|-------|
| `bash -n commands/bin/mbx`                         | Y     | N     |
| `mbx --help`                                       | Y     | N     |
| `python3 -m unittest discover -s tests`            | N     | N     |
| `shellcheck commands/bin/mbx commands/install.sh`  | N     | N     |

N: not run there, or not passing there. The unit tests run 35 cases on Linux: 34 pass, and `test_ssh_terminal_override_and_keyboard_resizes` fails on the tmux version here. shellcheck reports one warning (unused loop variable `depth`) and one note.


## Use

Requires Bash and tmux.

```sh
commands/install.sh        # creates ~/.local/bin/mbx, a symlink to this checkout
mbx ui                     # sidebar of all terminals; tap one to switch
mbx r a                    # create terminal a, or return to it
mbx status                 # inspect all ten terminals from outside tmux
```

`commands/install.sh --copy` installs a standalone copy. The full command list is in [docs/usage.md](docs/usage.md).


## Build

Nothing to build. Before a change:

```sh
bash -n commands/bin/mbx
python3 -m unittest discover -s tests -v
shellcheck commands/bin/mbx commands/install.sh
```


## License

MIT, see [LICENSE](LICENSE).
