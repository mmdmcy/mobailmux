# Settings


`mbx config` shows every setting, its value, and where the value comes from:

```text
SETTING     VALUE    FROM              MEANING
layout      top      file              where mbx ui lists the slots; auto is tabs on top below tabs-below columns
tab-label   folder   default           what a tab shows beside its slot letter
tabs-below  80       default           auto layout: tabs on top when the window is narrower than this
width       16       default           width of the sidebar
quiet       5        default           silence before a slot counts as quiet (yellow dot turns green)
save        30       default           how often the slots are saved for after a reboot
```

```bash
mbx config layout top        # change one; refused unless the value is allowed
mbx config layout            # one setting, with its allowed values
mbx config layout --reset    # back to the default
mbx config --format json     # all of them, for scripts
```

| Setting      | Allowed                    | Default  | Variable            |
| ------------ | -------------------------- | -------- | ------------------- |
| `layout`     | `auto`, `side`, `top`      | `auto`   | `MBX_UI_LAYOUT`     |
| `tab-label`  | `folder`, `program`        | `folder` | `MBX_UI_TAB_LABEL`  |
| `tabs-below` | columns, 1 or more         | `80`     | `MBX_UI_TABS_BELOW` |
| `width`      | columns, at least 8        | `16`     | `MBX_UI_WIDTH`      |
| `quiet`      | seconds, 1 or more         | `5`      | `MBX_QUIET_SECONDS` |
| `save`       | seconds, 1 or more         | `30`     | `MBX_SAVE_SECONDS`  |
| `ssh-terminal` | `auto`, `xterm-256color` | `auto` | `MBX_SSH_TERMINAL` |
| `agent-user` | `none`, an account name | `none` | `MBX_AGENT_USER` |
| `agent-root` | an absolute folder | `/srv/agents` | `MBX_AGENT_ROOT` |

They live in `~/.config/mobailmux/config` (or `$XDG_CONFIG_HOME/mobailmux/config`)
as `setting=value` lines, which you can also edit by hand. mbx reads the file,
never runs it, and refuses a value that is not allowed, naming the file. An
open `mbx ui` follows layout changes at once, and the background saver uses the new
`save` interval on its next round. A setting's variable wins over the file,
for one shell or one run; `mbx config` then names the variable under FROM.

### Phone terminal redraws

If an SSH app reports `TERM=linux`, tmux treats it as a Linux virtual console,
whose terminal description lacks an alternate screen. In an xterm-compatible
phone app this can leave old tab bars in scrollback when the keyboard changes
the terminal size. Set the app's terminal type to `xterm-256color`, or save an
SSH-only override on the host:

```bash
mbx config ssh-terminal xterm-256color
```

Detach with `Ctrl-b d`, then run `mbx ui` again. The slots keep running.
The setting applies to new outer SSH attachments (`mbx ui` and `mbx r`);
it does not change an attached client, a local console, or nested tmux.
`mbx config ssh-terminal --reset` restores the terminal type sent by the app.
