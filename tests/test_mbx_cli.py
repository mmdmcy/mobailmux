from __future__ import annotations

import json
import os
import shutil
import signal
import sqlite3
import stat
import subprocess
import tempfile
import time
import unittest
from pathlib import Path


REPO_ROOT = Path(__file__).resolve().parents[1]
MBX = REPO_ROOT / "commands" / "bin" / "mbx"
INSTALL = REPO_ROOT / "commands" / "install.sh"


FAKE_TMUX = r"""#!/usr/bin/env bash
set -euo pipefail

printf '%s\n' "$*" >> "$MBX_TMUX_LOG"
[[ "${MBX_TEST_TERM:-}" != 1 ]] || printf 'TERM=%s\n' "${TERM:-}" >> "$MBX_TMUX_LOG"

argument_after() {
  local wanted="$1"
  shift
  while (( $# > 1 )); do
    if [[ "$1" == "$wanted" ]]; then
      printf '%s\n' "$2"
      return 0
    fi
    shift
  done
  return 1
}

session_dir() {
  local target="${1%%:*}"
  printf '%s/%s\n' "$MBX_TMUX_STATE" "${target#=}"
}

read_value() {
  local directory="$1" field="$2"
  [[ -f "$directory/$field" ]] && head -n 1 "$directory/$field"
}

[[ "${1:-}" == -u ]] && shift

case "${1:-}" in
  has-session)
    directory="$(session_dir "${3:-}")"
    [[ -d "$directory" ]]
    ;;
  new-session)
    session="$(argument_after -s "$@")"
    workdir="$(argument_after -c "$@")"
    directory="$(session_dir "$session")"
    mkdir -p "$directory"
    printf '0\n' > "$directory/attached"
    printf 'bash\n' > "$directory/command"
    printf '%s\n' "$workdir" > "$directory/path"
    printf '0\n' > "$directory/dead"
    ;;
  display-message)
    target="$(argument_after -t "$@")"
    directory="$(session_dir "$target")"
    format="${*: -1}"
    case "$format" in
      '#{session_attached}') read_value "$directory" attached ;;
      '#{pane_current_command}') read_value "$directory" command ;;
      '#{pane_current_path}') read_value "$directory" path ;;
      '#{pane_dead}') read_value "$directory" dead ;;
      '#{window_activity}') read_value "$directory" activity ;;
    esac
    ;;
  kill-session)
    target="$(argument_after -t "$@")"
    directory="$(session_dir "$target")"
    rm -rf -- "$directory"
    ;;
  set-option|set-hook|bind-key|attach-session|switch-client|show-options|run-shell|source-file)
    [[ "${1:-}" == source-file ]] && cat >/dev/null || true
    ;;
  *)
    printf 'unexpected tmux command: %s\n' "$*" >&2
    exit 2
    ;;
esac
"""


class MbxCliTest(unittest.TestCase):
    @unittest.skipUnless(shutil.which("jq"), "jq is not installed")
    def test_web_history(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "history").mkdir()
            (root / "sessions.json").write_text(json.dumps([
                {"id": "abc", "title": "Usage [check]", "harness": "codex"},
                {"id": "xyz", "title": "Elsewhere"},
            ]))
            env = {"MBX_WEB_DATA_DIR": tmp}

            def history(*args):
                result, log = self.run_mbx("history", *args, env_overrides=env)
                self.assertEqual(log, "")
                return result

            result = history("--search", "USAGE [", "--format", "json")
            self.assertEqual([r["id"] for r in json.loads(result.stdout)], ["abc"])
            file = root / "history/abc.jsonl"
            file.write_text('{"role":"user","text":"first"}\n'
                            '{"role":"assistant","text":"last","tools":["private"]}\n')
            result = history("--id", "abc", "-n", "1", "--format", "json")
            self.assertEqual(json.loads(result.stdout),
                             [{"role": "assistant", "text": "last", "created_at": None}])
            for bad in ("../abc", "unknown"):
                self.assertNotEqual(history("--id", bad).returncode, 0)
            (root / "history/xyz.jsonl").symlink_to(file)
            self.assertNotEqual(history("--id", "xyz").returncode, 0)

    def run_mbx(
        self,
        *args: str,
        sessions: dict[str, dict[str, str]] | None = None,
        env_overrides: dict[str, str] | None = None,
    ) -> tuple[subprocess.CompletedProcess[str], str]:
        with tempfile.TemporaryDirectory() as temp_dir:
            root = Path(temp_dir)
            state = root / "state"
            state.mkdir()
            start_dir = root / "terminal-home"
            start_dir.mkdir()
            log = root / "tmux.log"
            log.touch()

            for name, values in (sessions or {}).items():
                directory = state / name
                directory.mkdir()
                defaults = {
                    "attached": "0",
                    "command": "bash",
                    "path": str(start_dir),
                    "dead": "0",
                    "activity": str(int(time.time())),
                }
                defaults.update(values)
                for field, value in defaults.items():
                    (directory / field).write_text(f"{value}\n", encoding="utf-8")

            fake_tmux = root / "tmux"
            fake_tmux.write_text(FAKE_TMUX, encoding="utf-8")
            fake_tmux.chmod(fake_tmux.stat().st_mode | stat.S_IXUSR)

            env = os.environ.copy()
            env.pop("TMUX", None)
            env.update(
                {
                    "PATH": f"{root}{os.pathsep}{env['PATH']}",
                    "MBX_TMUX_STATE": str(state),
                    "MBX_TMUX_LOG": str(log),
                    # `mbx stop` edits the snapshot; never the real one.
                    "XDG_STATE_HOME": str(root / "xdg-state"),
                    "XDG_CONFIG_HOME": str(root / "xdg-config"),
                }
            )
            if env_overrides:
                env.update(env_overrides)

            result = subprocess.run(
                [str(MBX), *args],
                check=False,
                capture_output=True,
                text=True,
                env=env,
                cwd=REPO_ROOT,
            )
            return result, log.read_text(encoding="utf-8")

    def test_status_reports_only_tmux_level_state(self) -> None:
        result, _ = self.run_mbx(
            "status",
            sessions={
                "mbx-a": {"command": "bash", "attached": "1", "path": "/terminal-home"},
                "mbx-b": {"command": "pi", "path": "/projects/site"},
                "mbx-c": {"command": "bash", "dead": "1"},
            },
        )

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertRegex(result.stdout, r"(?m)^a\s+IDLE\s+yes\s+bash\s+/terminal-home$")
        self.assertRegex(result.stdout, r"(?m)^b\s+ACTIVE\s+no\s+pi\s+/projects/site$")
        self.assertRegex(result.stdout, r"(?m)^c\s+EXITED\s+no\s+bash\s+")
        self.assertRegex(result.stdout, r"(?m)^j\s+EMPTY\s+-\s+-\s+-$")

    def test_status_can_target_one_slot(self) -> None:
        result, _ = self.run_mbx("status", "b")

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertRegex(result.stdout, r"(?m)^b\s+EMPTY")
        self.assertNotRegex(result.stdout, r"(?m)^a\s+")

    def test_check_distinguishes_working_quiet_done_and_empty(self) -> None:
        now = int(time.time())
        result, _ = self.run_mbx(
            "check",
            sessions={
                "mbx-a": {"command": "bash", "activity": str(now - 5)},
                "mbx-b": {"command": "pi", "activity": str(now - 5)},
                "mbx-c": {"command": "codex", "activity": str(now - 120)},
                "mbx-d": {"command": "codex", "dead": "1", "activity": str(now - 5)},
            },
            env_overrides={"MBX_QUIET_SECONDS": "60"},
        )

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertRegex(result.stdout, r"(?m)^a\s+DONE\s+-\s+bash\s+")
        self.assertRegex(result.stdout, r"(?m)^b\s+WORKING\s+[0-9]+s\s+pi\s+")
        self.assertRegex(result.stdout, r"(?m)^c\s+QUIET\s+1[12][0-9]s\s+codex\s+")
        self.assertRegex(result.stdout, r"(?m)^d\s+EXITED\s+-\s+codex\s+")
        self.assertRegex(result.stdout, r"(?m)^j\s+EMPTY\s+-\s+-\s+-$")

    def test_check_rejects_invalid_quiet_threshold(self) -> None:
        result, _ = self.run_mbx(
            "check", "a", env_overrides={"MBX_QUIET_SECONDS": "soon"}
        )

        self.assertNotEqual(result.returncode, 0)
        self.assertIn("quiet must be a number of seconds, 1 or more", result.stderr)
        self.assertIn("MBX_QUIET_SECONDS", result.stderr)

    def test_resume_creates_an_untouched_home_shell(self) -> None:
        result, log = self.run_mbx("r", "a")

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("Created terminal a.", result.stdout)
        self.assertIn(
            f"new-session -d -s mbx-a -n a -c {os.environ['HOME']}", log
        )
        self.assertIn("set-option -t mbx-a mouse on", log)
        self.assertIn("attach-session -t mbx-a", log)
        # Nothing is typed into the shell (a key binding may name send-keys).
        self.assertNotRegex(log, r"(?m)^send-keys")
        self.assertNotIn("clear", log)

    def test_resume_existing_terminal_only_attaches(self) -> None:
        result, log = self.run_mbx("r", "a", sessions={"mbx-a": {"command": "pi"}})

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("Returning to terminal a.", result.stdout)
        self.assertNotIn("new-session", log)
        self.assertIn("set-option -t mbx-a mouse on", log)
        self.assertIn("attach-session -t mbx-a", log)

    def test_copies_reach_the_system_clipboard(self) -> None:
        result, log = self.run_mbx("r", "a", sessions={"mbx-a": {}})

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("set-option -s set-clipboard on", log)
        # Every copy says so: a mouse release and Ctrl+C in a highlight copy,
        # then show "Copied N characters" (mbx __copied). Ctrl+C with no
        # selection cancels copy-mode without firing a stale copy toast, and
        # dragging inside a scroll split returns focus to the live view pane.
        for table in ("copy-mode", "copy-mode-vi"):
            self.assertRegex(
                log,
                rf"bind-key -T {table} MouseDragEnd1Pane if-shell -F #\{{\==:#\{{@mbx_role\}},scroll\}} .*select-pane -D.*send-keys -X copy-pipe-and-cancel ; run-shell -b \".*mbx __copied",
            )
            for event in ("DoubleClick1Pane", "TripleClick1Pane"):
                self.assertRegex(
                    log,
                    rf"bind-key -T {table} {event} if-shell -F -t = #\{{\==:#\{{@mbx_role\}},scroll\}} .*copy-pipe ; run-shell -b \".*mbx __copied.*select-pane -D.*copy-pipe-and-cancel",
                )
            self.assertRegex(
                log,
                rf"bind-key -T {table} C-c if-shell -F #\{{\s*selection_present\}} send-keys -X copy-pipe-and-cancel ; run-shell -b \".*mbx __copied.*send-keys -X cancel",
            )
        if shutil.which("pbcopy"):
            self.assertIn("set-option -s copy-command pbcopy", log)
            self.assertIn("set-hook -g pane-set-clipboard", log)

    def test_resume_inside_tmux_switches_client(self) -> None:
        result, log = self.run_mbx(
            "r",
            "a",
            sessions={"mbx-a": {}},
            env_overrides={"TMUX": "/tmp/tmux,1,0"},
        )

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("switch-client -t mbx-a", log)
        self.assertNotIn("attach-session", log)

    def test_resume_rejects_directory_or_harness_arguments(self) -> None:
        result, _ = self.run_mbx("r", "a", "/some/project")

        self.assertNotEqual(result.returncode, 0)
        self.assertIn("exactly one slot", result.stderr)

    def test_stop_all_does_not_touch_unrelated_tmux_sessions(self) -> None:
        result, log = self.run_mbx(
            "stop", "all", sessions={"mbx-a": {}, "mbx-j": {}, "other": {}}
        )

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("kill-session -t mbx-a", log)
        self.assertIn("kill-session -t mbx-j", log)
        self.assertNotIn("kill-session -t other", log)

    def test_invalid_slot_is_rejected(self) -> None:
        result, _ = self.run_mbx("r", "k")

        self.assertNotEqual(result.returncode, 0)
        self.assertIn("expected a through j", result.stderr)

    def test_help_describes_plain_terminals(self) -> None:
        result = subprocess.run(
            [str(MBX), "help"], check=False, capture_output=True, text=True
        )

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("ten plain tmux terminals", result.stdout)
        self.assertIn("never runs, clears, or restarts", result.stdout)
        self.assertIn("Mouse-wheel scrolling is enabled", result.stdout)
        self.assertIn("mbx check", result.stdout)
        self.assertIn("mbx ui", result.stdout)
        self.assertNotIn("Pi", result.stdout)
        self.assertNotIn("harness", result.stdout)

    def test_bare_command_shows_help(self) -> None:
        result = subprocess.run(
            [str(MBX)], check=False, capture_output=True, text=True
        )

        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("mbx r <a-j>", result.stdout)

    def test_terminal_override_is_only_for_outer_ssh_attachments(self) -> None:
        for ssh, nested, expected in ((True, False, "xterm-256color"),
                                      (False, False, "linux"),
                                      (True, True, "linux")):
            with self.subTest(ssh=ssh, nested=nested):
                result, log = self.run_mbx("r", "a", sessions={"mbx-a": {}},
                    env_overrides={"TERM": "linux", "MBX_SSH_TERMINAL": "xterm-256color",
                                   "SSH_TTY": "/dev/pts/test" if ssh else "",
                                   "SSH_CONNECTION": "", "TMUX": "/tmp/test,1,0" if nested else "",
                                   "MBX_TEST_TERM": "1"})
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(log.splitlines()[-1], f"TERM={expected}")
        result, _ = self.run_mbx("config", "ssh-terminal", "invalid")
        self.assertNotEqual(result.returncode, 0)

    def test_ui_rejects_arguments_and_bad_width(self) -> None:
        result, _ = self.run_mbx("ui", "a")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("ui does not accept arguments", result.stderr)

        result, log = self.run_mbx("ui", env_overrides={"MBX_UI_WIDTH": "3"})
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("MBX_UI_WIDTH", result.stderr)
        self.assertEqual(log, "")

        result, log = self.run_mbx("ui", env_overrides={"MBX_UI_LAYOUT": "left"})
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("layout must be auto, side or top", result.stderr)
        self.assertIn("MBX_UI_LAYOUT", result.stderr)
        self.assertEqual(log, "")

        # Refused up front, not by a sidebar that keeps failing to draw.
        result, log = self.run_mbx("ui", env_overrides={"MBX_QUIET_SECONDS": "0"})
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("MBX_QUIET_SECONDS", result.stderr)
        self.assertEqual(log, "")

    def test_stop_forgets_slots_in_the_snapshot(self) -> None:
        with tempfile.TemporaryDirectory() as state:
            snapshot = Path(state) / "mobailmux" / "slots.tsv"
            snapshot.parent.mkdir()
            snapshot.write_text("a\t/tmp\t\nb\t/tmp\tclaude --continue\n")
            env = {"XDG_STATE_HOME": state}

            result, _ = self.run_mbx(
                "stop", "a", sessions={"mbx-a": {}}, env_overrides=env
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(snapshot.read_text(), "b\t/tmp\tclaude --continue\n")

            result, _ = self.run_mbx("stop", "all", env_overrides=env)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertFalse(snapshot.exists())

    def test_config_lists_sets_and_resets_settings(self) -> None:
        with tempfile.TemporaryDirectory() as config_home:
            env = {"XDG_CONFIG_HOME": config_home}
            config = Path(config_home) / "mobailmux" / "config"

            result, _ = self.run_mbx("config", env_overrides=env)
            self.assertEqual(result.returncode, 0, result.stderr)
            for key in ("layout", "tab-label", "tabs-below", "width", "quiet", "save"):
                self.assertIn(key, result.stdout)
            self.assertRegex(result.stdout, r"layout\s+auto\s+default")

            result, _ = self.run_mbx("config", "layout", "top", env_overrides=env)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("layout: auto -> top", result.stdout)
            self.assertIn("layout=top", config.read_text())

            # A hand-written line survives a change to another setting.
            config.write_text(config.read_text() + "# mine\n")
            result, _ = self.run_mbx("config", "tab-label", "program", env_overrides=env)
            self.assertEqual(result.returncode, 0, result.stderr)

            for args, message in (
                (("layout", "sideways"), "layout must be auto, side or top"),
                (("width", "5"), "width must be a number of columns, at least 8"),
                (("colour", "red"), "unknown setting: colour"),
                (("layout", "top", "--reset"), "not both"),
            ):
                before = config.read_text()
                result, _ = self.run_mbx("config", *args, env_overrides=env)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(message, result.stderr)
                self.assertEqual(config.read_text(), before)

            result, _ = self.run_mbx("config", "--format", "json", env_overrides=env)
            self.assertEqual(result.returncode, 0, result.stderr)
            data = json.loads(result.stdout)
            self.assertEqual(data["file"], str(config))
            values = {row["setting"]: (row["value"], row["from"]) for row in data["settings"]}
            self.assertEqual(values["layout"], ("top", "file"))
            self.assertEqual(values["tab-label"], ("program", "file"))
            self.assertEqual(values["width"], ("16", "default"))

            # The variable wins over the file, and says so.
            result, _ = self.run_mbx(
                "config", "layout", env_overrides={**env, "MBX_UI_LAYOUT": "side"}
            )
            self.assertRegex(result.stdout, r"layout\s+side\s+MBX_UI_LAYOUT")

            result, _ = self.run_mbx("config", "layout", "--reset", env_overrides=env)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("layout: top -> auto", result.stdout)
            text = config.read_text()
            self.assertNotIn("layout=", text)
            self.assertIn("tab-label=program", text)
            self.assertIn("# mine", text)

    def test_ui_refuses_a_bad_setting_in_the_file(self) -> None:
        with tempfile.TemporaryDirectory() as config_home:
            config = Path(config_home) / "mobailmux" / "config"
            config.parent.mkdir()
            config.write_text("width=3\n")
            result, log = self.run_mbx("ui", env_overrides={"XDG_CONFIG_HOME": config_home})
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("width must be a number of columns, at least 8", result.stderr)
            self.assertIn(str(config), result.stderr)
            self.assertEqual(log, "")

    def test_copy_install_contains_only_the_command(self) -> None:
        with tempfile.TemporaryDirectory() as temp_dir:
            result = subprocess.run(
                [str(INSTALL), "--prefix", temp_dir, "--copy"],
                check=False,
                capture_output=True,
                text=True,
            )

            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertTrue((Path(temp_dir) / "bin" / "mbx").is_file())
            self.assertFalse((Path(temp_dir) / "libexec").exists())


@unittest.skipUnless(shutil.which("tmux"), "tmux is not installed")
class MbxUiTmuxTest(unittest.TestCase):
    """Drives `mbx ui` inside a real, isolated tmux server."""

    def setUp(self) -> None:
        # Short paths: tmux socket paths are limited to about 100 bytes.
        self.outer = tempfile.mkdtemp(prefix="mbxo", dir="/tmp")
        self.inner = tempfile.mkdtemp(prefix="mbxi", dir="/tmp")
        self.addCleanup(self.cleanup)

    def cleanup(self) -> None:
        for directory in (self.outer, self.inner):
            self.tmux(directory, "kill-server", check=False)
            shutil.rmtree(directory, ignore_errors=True)

    def tmux(
        self, directory: str, *args: str, check: bool = True
    ) -> subprocess.CompletedProcess[str]:
        env = {k: v for k, v in os.environ.items() if k != "TMUX"}
        env["TMUX_TMPDIR"] = directory
        # The UI's saver must never write the real ~/.local/state snapshot.
        env["XDG_STATE_HOME"] = self.outer
        env["XDG_CONFIG_HOME"] = os.path.join(self.outer, "config")
        return subprocess.run(
            ["tmux", *args], check=check, capture_output=True, text=True, env=env
        )

    def wait_for(self, predicate, timeout: float = 15.0) -> None:
        deadline = time.time() + timeout
        while time.time() < deadline:
            if predicate():
                return
            time.sleep(0.1)
        self.fail("timed out waiting for the UI")

    def screen(self) -> str:
        return self.tmux(self.outer, "capture-pane", "-p", "-t", "harness").stdout

    def viewed_sessions(self) -> list[str]:
        clients = self.tmux(
            self.inner, "list-clients", "-F", "#{client_session}", check=False
        ).stdout.split()
        return [name for name in clients if not name.startswith("mbx-ui-")]

    def tap(self, row: int, col: int = 3) -> None:
        self.tmux(
            self.outer, "send-keys", "-t", "harness", "-l",
            f"\x1b[<0;{col};{row}M\x1b[<0;{col};{row}m",
        )

    def ui_option(self, name: str) -> str:
        sessions = self.tmux(self.inner, "ls", "-F", "#S", check=False).stdout.split()
        ui = [s for s in sessions if s.startswith("mbx-ui-")]
        if not ui:
            return ""
        return self.tmux(
            self.inner, "show-options", "-qv", "-t", f"={ui[0]}:", name, check=False
        ).stdout.strip()

    def test_ssh_terminal_override_and_keyboard_resizes(self) -> None:
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-a", "sleep 600")
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-b", "sleep 600")
        result = self.mbx_inner("config", "ssh-terminal", "xterm-256color")
        self.assertEqual(result.returncode, 0, result.stderr)
        command = (
            f"env -u TMUX TERM=linux SSH_TTY=/dev/pts/test "
            f"TMUX_TMPDIR={self.inner} {MBX} ui; sleep 600"
        )
        self.tmux(self.outer, "new-session", "-d", "-s", "harness",
                  "-x", "52", "-y", "44", command)
        self.wait_for(lambda: "b" in self.ui_option("@mbx_cols"))
        # The sidebar can draw before the outer SSH client attaches.
        self.wait_for(lambda: "mbx-ui-" in self.tmux(
            self.inner, "list-clients", "-F", "#{client_session}"
        ).stdout)
        clients = self.tmux(self.inner, "list-clients", "-F",
                            "#{client_session} #{client_termname}").stdout
        self.assertRegex(clients, r"mbx-ui-\d+ xterm-256color")
        # The outer terminal is in its alternate screen, so resizing cannot
        # accumulate old tab bars in its normal scrollback.
        self.assertEqual(self.tmux(self.outer, "display-message", "-p",
                                  "-t", "harness", "#{alternate_on}").stdout.strip(), "1")
        for height, slot in ((24, "b"), (44, "a"), (24, "b"), (44, "a")):
            self.tmux(self.outer, "resize-window", "-t", "harness", "-y", str(height))
            self.wait_for(lambda: len(self.screen().splitlines()) == height)
            self.tap(1, self.ui_option("@mbx_cols").index(slot) + 1)
            self.wait_for(lambda: self.viewed_sessions() == [f"mbx-{slot}"])
            self.wait_for(lambda: self.screen().splitlines()[1] == "─" * 52)
            self.assertEqual(sum("a●" in line for line in self.screen().splitlines()), 1)

    def test_sidebar_lists_slots_and_taps_switch_the_view(self) -> None:
        home = os.environ["HOME"]
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-a", "-c", home)
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-c", "sleep 600")
        command = f"env -u TMUX TMUX_TMPDIR={self.inner} {MBX} ui; sleep 600"
        self.tmux(
            self.outer, "new-session", "-d", "-s", "harness",
            "-x", "100", "-y", "20", command,
        )

        # Not "+ new" alone: the view's "Tap + new." can show before the
        # sidebar draws. The sidebar draws all its rows in one go.
        self.wait_for(lambda: " c " in self.screen())
        self.assertIn(" a ", self.screen())
        self.assertIn("+ new", self.screen())
        self.wait_for(lambda: self.viewed_sessions() == ["mbx-a"])

        self.tap(5)  # rows 1-2 are the header; slot c is on rows 5-6
        self.wait_for(lambda: self.viewed_sessions() == ["mbx-c"])

        self.tap(8)  # "+ new" creates the first empty slot, b
        self.wait_for(lambda: self.viewed_sessions() == ["mbx-b"])

        self.tmux(self.outer, "send-keys", "-t", "harness", "C-b", "d")
        # Detaching closes only the UI; every slot keeps running.
        self.wait_for(
            lambda: sorted(self.tmux(self.inner, "ls", "-F", "#S").stdout.split())
            == ["mbx-a", "mbx-b", "mbx-c"]
        )

    def test_exiting_last_slot_closes_ui_cleanly(self) -> None:
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-a", "bash --norc --noprofile")
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-b", "bash --norc --noprofile")
        command = (
            f"env -u TMUX TMUX_TMPDIR={self.inner} {MBX} ui; "
            "echo MBX_UI_EXITED; sleep 600"
        )
        self.tmux(
            self.outer, "new-session", "-d", "-s", "harness",
            "-x", "100", "-y", "20", command,
        )
        self.wait_for(lambda: self.viewed_sessions() == ["mbx-a"])

        # Closing slot a while slot b remains switches the UI to slot b.
        self.tmux(self.outer, "send-keys", "-t", "harness", "exit", "Enter")
        self.wait_for(lambda: self.viewed_sessions() == ["mbx-b"])
        self.assertNotIn("MBX_UI_EXITED", self.screen())

        # Closing the last remaining slot exits mbx ui cleanly back to the shell.
        self.tmux(self.outer, "send-keys", "-t", "harness", "exit", "Enter")
        self.wait_for(lambda: "MBX_UI_EXITED" in self.screen())
        self.assertNotIn("No terminals", self.screen())
        self.assertEqual(
            self.tmux(self.inner, "ls", "-F", "#S", check=False).stdout.split(),
            [],
        )

    def test_detach_controls_and_command_leave_ui_keeping_slots(self) -> None:
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-a", "bash --norc --noprofile")

        # 1. Sidebar "× detach" closes the UI while keeping mbx-a alive.
        command = (
            f"env -u TMUX TMUX_TMPDIR={self.inner} {MBX} ui; "
            "echo DETACHED_SIDE; sleep 600"
        )
        self.tmux(
            self.outer, "new-session", "-d", "-s", "harness",
            "-x", "100", "-y", "20", command,
        )
        self.wait_for(lambda: "× detach" in self.screen())
        rows = self.ui_option("@mbx_rows")
        self.tap(rows.index("Q") + 1)
        self.wait_for(lambda: "DETACHED_SIDE" in self.screen())
        self.assertEqual(
            self.tmux(self.inner, "ls", "-F", "#S").stdout.split(),
            ["mbx-a"],
        )
        self.tmux(self.outer, "kill-session", "-t", "harness")

        # 2. Top tab bar "×" closes the UI while keeping mbx-a alive.
        command = (
            f"env -u TMUX TMUX_TMPDIR={self.inner} {MBX} ui; "
            "echo DETACHED_TOP; sleep 600"
        )
        self.tmux(
            self.outer, "new-session", "-d", "-s", "harness",
            "-x", "50", "-y", "20", command,
        )
        self.wait_for(lambda: "Q" in self.ui_option("@mbx_cols"))
        cols = self.ui_option("@mbx_cols")
        self.tap(1, cols.index("Q") + 1)
        self.wait_for(lambda: "DETACHED_TOP" in self.screen())
        self.assertEqual(
            self.tmux(self.inner, "ls", "-F", "#S").stdout.split(),
            ["mbx-a"],
        )
        self.tmux(self.outer, "kill-session", "-t", "harness")

        # 3. `mbx detach` inside a viewed slot closes the UI keeping mbx-a alive.
        command = (
            f"env -u TMUX TMUX_TMPDIR={self.inner} {MBX} ui; "
            "echo DETACHED_CMD; sleep 600"
        )
        self.tmux(
            self.outer, "new-session", "-d", "-s", "harness",
            "-x", "100", "-y", "20", command,
        )
        self.wait_for(lambda: self.viewed_sessions() == ["mbx-a"])
        self.tmux(self.outer, "send-keys", "-t", "harness", f"{MBX} detach", "Enter")
        self.wait_for(lambda: "DETACHED_CMD" in self.screen())
        self.assertEqual(
            self.tmux(self.inner, "ls", "-F", "#S").stdout.split(),
            ["mbx-a"],
        )

        # 4. `mbx detach` outside tmux fails cleanly.
        outside = self.mbx_inner("detach")
        self.assertNotEqual(outside.returncode, 0)
        self.assertIn("not inside a Mobailmux terminal", outside.stderr)

    def test_sidebar_comes_back_after_it_exits(self) -> None:
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-a", "sleep 600")
        command = f"env -u TMUX TMUX_TMPDIR={self.inner} {MBX} ui; sleep 600"
        self.tmux(
            self.outer, "new-session", "-d", "-s", "harness",
            "-x", "100", "-y", "20", command,
        )
        # The UI client attaches last, once every option and hook is set.
        self.wait_for(
            lambda: any(
                name.startswith("mbx-ui-")
                for name in self.tmux(
                    self.inner, "list-clients", "-F", "#{client_session}"
                ).stdout.split()
            )
        )

        def sidebar_pid() -> str:
            panes = self.tmux(
                self.inner, "list-panes", "-a", "-F",
                "#{@mbx_role} #{pane_dead} #{@mbx_pid}",
            ).stdout.splitlines()
            alive = [p.split()[2] for p in panes if p.startswith("sidebar 0 ")]
            return alive[0] if alive else ""

        self.wait_for(lambda: sidebar_pid() != "")
        first = sidebar_pid()
        os.kill(int(first), signal.SIGKILL)
        self.wait_for(lambda: sidebar_pid() not in ("", first))
        self.wait_for(lambda: "+ new" in self.screen())

    def test_narrow_window_shows_tabs_on_top(self) -> None:
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-a", "-c", self.inner)
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-c", "sleep 600")
        command = f"env -u TMUX TMUX_TMPDIR={self.inner} {MBX} ui; sleep 600"
        # A phone in portrait: narrower than 80 columns.
        self.tmux(
            self.outer, "new-session", "-d", "-s", "harness",
            "-x", "50", "-y", "20", command,
        )

        self.wait_for(lambda: " c" in self.screen().splitlines()[0])
        first, border = self.screen().splitlines()[:2]
        self.assertTrue(first.startswith(" a○ "), first)
        self.assertIn(" + ", first)
        self.assertTrue(first.rstrip().endswith("×"), first)
        self.assertNotIn("MOBAILMUX", self.screen())
        self.assertEqual(set(border), {"─"})
        self.wait_for(lambda: self.viewed_sessions() == ["mbx-a"])

        # Taps pick a tab by column: c's tab, then "+" for the first empty slot.
        self.wait_for(lambda: "c" in self.ui_option("@mbx_cols"))
        cols = self.ui_option("@mbx_cols")
        self.tap(1, cols.index("c") + 1)
        self.wait_for(lambda: self.viewed_sessions() == ["mbx-c"])
        self.tap(1, cols.index("+") + 1)
        self.wait_for(lambda: self.viewed_sessions() == ["mbx-b"])

        # Turned sideways, it becomes the sidebar; and back again.
        self.tmux(self.outer, "resize-window", "-t", "harness", "-x", "120")
        self.wait_for(lambda: "MOBAILMUX" in self.screen())
        self.tmux(self.outer, "resize-window", "-t", "harness", "-x", "50")
        self.wait_for(lambda: self.screen().startswith(" a"))
        self.assertNotIn("MOBAILMUX", self.screen())

    def mbx_inner(self, *args: str) -> subprocess.CompletedProcess[str]:
        env = {k: v for k, v in os.environ.items() if k != "TMUX"}
        env.update(
            TMUX_TMPDIR=self.inner, XDG_STATE_HOME=self.outer,
            XDG_CONFIG_HOME=os.path.join(self.outer, "config"),
        )
        return subprocess.run(
            [str(MBX), *args], check=False, capture_output=True, text=True, env=env
        )

    def test_config_changes_an_open_ui(self) -> None:
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-a", "-c", self.inner)
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-c", "sleep 600")
        command = f"env -u TMUX TMUX_TMPDIR={self.inner} {MBX} ui; sleep 600"
        self.tmux(
            self.outer, "new-session", "-d", "-s", "harness",
            "-x", "100", "-y", "20", command,
        )
        self.wait_for(lambda: "+ new" in self.screen())

        result = self.mbx_inner("config", "layout", "top")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("applied to 1 open mbx ui", result.stdout)
        self.wait_for(lambda: self.screen().startswith(" a"))
        self.assertNotIn("MOBAILMUX", self.screen())

        self.mbx_inner("config", "tab-label", "program")
        self.wait_for(lambda: "sleep" in self.screen().splitlines()[0])

        self.mbx_inner("config", "layout", "--reset")  # 100 columns: the sidebar
        self.wait_for(lambda: "MOBAILMUX" in self.screen())

    def test_layout_can_be_fixed(self) -> None:
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-a", "sleep 600")
        command = (
            f"env -u TMUX TMUX_TMPDIR={self.inner} MBX_UI_LAYOUT=side {MBX} ui;"
            " sleep 600"
        )
        self.tmux(
            self.outer, "new-session", "-d", "-s", "harness",
            "-x", "50", "-y", "20", command,
        )
        self.wait_for(lambda: "+ new" in self.screen())
        self.assertEqual(self.ui_option("@mbx_layout"), "side")

    def test_selecting_slot_exits_copy_mode(self) -> None:
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-a", "sleep 600")
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-b", "sleep 600")
        command = f"env -u TMUX TMUX_TMPDIR={self.inner} {MBX} ui; sleep 600"
        self.tmux(
            self.outer, "new-session", "-d", "-s", "harness",
            "-x", "50", "-y", "20", command,
        )
        self.wait_for(lambda: self.viewed_sessions() == ["mbx-a"])
        self.tmux(self.inner, "copy-mode", "-t", "mbx-b:0.0")
        in_mode = self.tmux(
            self.inner, "display-message", "-p", "-t", "mbx-b:0.0", "#{pane_in_mode}"
        ).stdout.strip()
        self.assertNotEqual(in_mode, "0")

        self.wait_for(lambda: "b" in self.ui_option("@mbx_cols"))
        cols = self.ui_option("@mbx_cols")
        self.tap(1, cols.index("b") + 1)
        self.wait_for(lambda: self.viewed_sessions() == ["mbx-b"])
        in_mode = self.tmux(
            self.inner, "display-message", "-p", "-t", "mbx-b:0.0", "#{pane_in_mode}"
        ).stdout.strip()
        self.assertEqual(in_mode, "0")

        # Also clears copy-mode when re-tapping the currently viewed slot.
        self.tmux(self.inner, "copy-mode", "-t", "mbx-b:0.0")
        self.assertNotEqual(
            self.tmux(
                self.inner, "display-message", "-p", "-t", "mbx-b:0.0", "#{pane_in_mode}"
            ).stdout.strip(),
            "0",
        )
        self.tap(1, cols.index("b") + 1)
        self.wait_for(
            lambda: self.tmux(
                self.inner, "display-message", "-p", "-t", "mbx-b:0.0", "#{pane_in_mode}"
            ).stdout.strip() == "0"
        )

    def test_scroll_type_exits_copy_mode_and_forwards_keys(self) -> None:
        out = Path(self.outer) / "typed.bin"
        self.tmux(
            self.inner, "new-session", "-d", "-s", "mbx-a", "-x", "100", "-y", "24",
            f"bash -c 'for i in $(seq 1 80); do echo line-$i; done; stty -echo -icanon min 1 time 0; exec cat >> {out}'",
        )
        command = f"env -u TMUX TMUX_TMPDIR={self.inner} {MBX} ui; sleep 600"
        self.tmux(
            self.outer, "new-session", "-d", "-s", "harness",
            "-x", "120", "-y", "24", command,
        )
        self.wait_for(lambda: self.viewed_sessions() == ["mbx-a"])
        self.wait_for(lambda: "↑ scroll" in self.screen())
        # Low escape-time and raised history-limit are applied to the server.
        self.assertEqual(
            self.tmux(self.inner, "show-options", "-sv", "escape-time").stdout.strip(), "10"
        )
        self.assertGreaterEqual(
            int(self.tmux(self.inner, "show-options", "-gv", "history-limit").stdout.strip()),
            10000,
        )

        # Wait until cat is listening on stdin.
        self.wait_for(lambda: "line-80" in self.tmux(
            self.inner, "capture-pane", "-p", "-t", "mbx-a:0.0"
        ).stdout)
        time.sleep(0.2)

        def in_mode(target: str) -> str:
            return self.tmux(
                self.inner, "display-message", "-p", "-t", target, "#{pane_in_mode}"
            ).stdout.strip()

        def read_after(offset: int) -> bytes:
            if not out.exists():
                return b""
            return out.read_bytes()[offset:]

        # Wheel up over the view pane enters copy-mode; wheel up over sidebar does not.
        self.tmux(self.outer, "send-keys", "-t", "harness", "-l", "\x1b[<64;40;10M")
        self.wait_for(lambda: in_mode("mbx-a:0.0") == "1")
        sidebar = self.ui_option("@mbx_sidebar_pane")
        self.tmux(self.outer, "send-keys", "-t", "harness", "-l", "\x1b[<64;5;5M")
        time.sleep(0.15)
        self.assertEqual(in_mode(sidebar), "0")

        # Escape exits copy-mode promptly (nested escape-time=10 instead of 2x500ms).
        t0 = time.monotonic()
        self.tmux(self.outer, "send-keys", "-t", "harness", "Escape")
        self.wait_for(lambda: in_mode("mbx-a:0.0") == "0", timeout=2.0)
        elapsed_ms = (time.monotonic() - t0) * 1000
        self.assertLess(elapsed_ms, 500, f"Escape took {elapsed_ms:.0f} ms")

        # Typing printable characters (including former copy-mode traps g, q, f,
        # t, Space, quotes, #, $, \) exits copy-mode and forwards the character.
        for code in range(0x20, 0x7f):
            ch = chr(code)
            self.tmux(self.inner, "copy-mode", "-e", "-t", "mbx-a:0.0")
            before = out.stat().st_size if out.exists() else 0
            if ch == ";":
                self.tmux(self.outer, "send-keys", "-t", "harness", "-H", "3b")
            else:
                self.tmux(self.outer, "send-keys", "-t", "harness", "-l", ch)
            self.wait_for(lambda: in_mode("mbx-a:0.0") == "0" and read_after(before) == ch.encode(), timeout=2.0)

        # Special keys BSpace, Enter, Tab also exit copy-mode and pass through.
        for key, expected in (("BSpace", (b"\x7f", b"\x08")), ("Enter", (b"\r", b"\n")), ("Tab", (b"\t",))):
            self.tmux(self.inner, "copy-mode", "-e", "-t", "mbx-a:0.0")
            before = out.stat().st_size if out.exists() else 0
            self.tmux(self.outer, "send-keys", "-t", "harness", key)
            self.wait_for(lambda: in_mode("mbx-a:0.0") == "0" and read_after(before) in expected, timeout=2.0)

        # copy-mode-vi Escape is rebound to cancel instead of clear-selection.
        vi_esc = [
            line for line in self.tmux(self.inner, "list-keys", "-T", "copy-mode-vi").stdout.splitlines()
            if " Escape " in line
        ]
        self.assertTrue(any("cancel" in line for line in vi_esc), vi_esc)

    def test_scroll_split_allows_scrolling_while_typing(self) -> None:
        out = Path(self.outer) / "split-typed.bin"
        self.tmux(
            self.inner, "new-session", "-d", "-s", "mbx-a", "-x", "100", "-y", "24",
            f"bash -c 'for i in $(seq 1 80); do echo convo-$i; done; stty -echo -icanon min 1 time 0; exec cat >> {out}'",
        )
        command = f"env -u TMUX TMUX_TMPDIR={self.inner} {MBX} ui; sleep 600"
        self.tmux(
            self.outer, "new-session", "-d", "-s", "harness",
            "-x", "120", "-y", "30", command,
        )
        self.wait_for(lambda: self.viewed_sessions() == ["mbx-a"])
        self.wait_for(lambda: "↑ scroll" in self.screen())
        self.wait_for(lambda: "convo-80" in self.tmux(
            self.inner, "capture-pane", "-p", "-t", "mbx-a:0.0"
        ).stdout)

        # Open the read-only scrollback split by tapping "↑ scroll".
        rows = self.ui_option("@mbx_rows")
        self.tap(rows.index("S") + 1)
        self.wait_for(lambda: self.ui_option("@mbx_scroll_pane") != "")
        scroll_pane = self.ui_option("@mbx_scroll_pane")
        view_pane = self.ui_option("@mbx_view_pane")
        self.wait_for(lambda: "× scroll" in self.screen())

        # The slot session itself stays a single pane (other devices unaffected).
        self.assertEqual(
            len(self.tmux(self.inner, "list-panes", "-t", "mbx-a").stdout.splitlines()), 1
        )
        # Focus stays in the live view pane.
        self.assertEqual(
            self.tmux(self.inner, "display-message", "-p", "-t", view_pane, "#{pane_active}").stdout.strip(),
            "1",
        )

        # Wheel up in the top scroll pane scrolls it without stealing focus.
        self.tmux(self.outer, "send-keys", "-t", "harness", "-l", "\x1b[<64;40;3M")
        self.wait_for(lambda: int(
            self.tmux(self.inner, "display-message", "-p", "-t", scroll_pane, "#{scroll_position}").stdout.strip() or "0"
        ) > 0)
        self.assertEqual(
            self.tmux(self.inner, "display-message", "-p", "-t", view_pane, "#{pane_active}").stdout.strip(),
            "1",
        )

        # Typing lands in the live slot while the scroll split stays scrolled up.
        self.tmux(self.outer, "send-keys", "-t", "harness", "-l", "reading while typing")
        self.wait_for(lambda: out.exists() and b"reading while typing" in out.read_bytes())
        self.assertGreater(
            int(self.tmux(self.inner, "display-message", "-p", "-t", scroll_pane, "#{scroll_position}").stdout.strip() or "0"),
            0,
        )

        # Clicking inside the scroll split must NOT steal focus from the live view pane.
        self.tmux(self.outer, "send-keys", "-t", "harness", "-l", "\x1b[<0;40;3M\x1b[<0;40;3m")
        time.sleep(0.15)
        self.assertEqual(
            self.tmux(self.inner, "display-message", "-p", "-t", view_pane, "#{pane_active}").stdout.strip(),
            "1",
        )
        self.tmux(self.outer, "send-keys", "-t", "harness", "-l", "after-scroll-click")
        self.wait_for(lambda: b"after-scroll-click" in out.read_bytes())

        # Drag-selecting inside the scroll split copies without trapping focus in sleep.
        self.tmux(self.outer, "send-keys", "-t", "harness", "-l", "\x1b[<0;25;3M\x1b[<32;35;3M\x1b[<0;35;3m")
        self.wait_for(lambda: self.tmux(
            self.inner, "display-message", "-p", "-t", view_pane, "#{pane_active}"
        ).stdout.strip() == "1")
        self.tmux(self.outer, "send-keys", "-t", "harness", "-l", "after-scroll-drag")
        self.wait_for(lambda: b"after-scroll-drag" in out.read_bytes())

        # If the sidebar ever becomes active, clicking inside view focuses view (-t =).
        sidebar_pane = self.ui_option("@mbx_sidebar_pane")
        self.tmux(self.inner, "select-pane", "-t", sidebar_pane)
        self.tmux(self.outer, "send-keys", "-t", "harness", "-l", "\x1b[<0;50;22M\x1b[<0;50;22m")
        self.wait_for(lambda: self.tmux(
            self.inner, "display-message", "-p", "-t", view_pane, "#{pane_active}"
        ).stdout.strip() == "1")

        # Resizing wider keeps the scroll split intact (no 3-column scramble).
        self.tmux(self.outer, "resize-window", "-t", "harness", "-x", "180", "-y", "40")
        self.wait_for(lambda: self.tmux(
            self.inner, "display-message", "-p", "-t", view_pane, "#{pane_width}"
        ).stdout.strip() == "163")
        self.assertEqual(self.ui_option("@mbx_scroll_pane"), scroll_pane)
        self.assertEqual(
            self.tmux(self.inner, "display-message", "-p", "-t", scroll_pane, "#{pane_width}").stdout.strip(),
            "163",
        )

        # Shrinking to narrow tab layout closes the scroll split cleanly.
        self.tmux(self.outer, "resize-window", "-t", "harness", "-x", "50", "-y", "24")
        self.wait_for(lambda: self.ui_option("@mbx_layout") == "top")
        self.wait_for(lambda: self.ui_option("@mbx_scroll_pane") == "")

        # Back to wide layout: toggle open and closed via sidebar tap.
        self.tmux(self.outer, "resize-window", "-t", "harness", "-x", "120", "-y", "30")
        self.wait_for(lambda: "↑ scroll" in self.screen())
        rows = self.ui_option("@mbx_rows")
        self.tap(rows.index("S") + 1)
        self.wait_for(lambda: self.ui_option("@mbx_scroll_pane") != "")
        self.tap(rows.index("S") + 1)
        self.wait_for(lambda: self.ui_option("@mbx_scroll_pane") == "")
        self.wait_for(lambda: "↑ scroll" in self.screen())

    def test_rapid_resizes_keep_sidebar_width_and_follow_config_updates(self) -> None:
        long_dir = Path(self.outer) / "workspace-long-folder-name"
        long_dir.mkdir()
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-a", "-c", str(long_dir), "sleep 600")
        self.tmux(self.inner, "new-session", "-d", "-s", "mbx-b", "-c", str(long_dir), "sleep 600")
        # Long refresh interval proves SIGWINCH/USR1 wake the sidebar directly.
        command = f"env -u TMUX TMUX_TMPDIR={self.inner} MBX_UI_REFRESH=10 {MBX} ui; sleep 600"
        self.tmux(
            self.outer, "new-session", "-d", "-s", "harness",
            "-x", "120", "-y", "36", command,
        )
        self.wait_for(lambda: "MOBAILMUX" in self.screen())
        self.wait_for(lambda: self.viewed_sessions() == ["mbx-a"])
        sidebar = self.ui_option("@mbx_sidebar_pane")

        def dims() -> tuple[int, int, int, str]:
            parts = self.tmux(
                self.inner, "display-message", "-p", "-t", sidebar,
                "#{window_width} #{pane_width} #{pane_height} #{@mbx_layout}",
            ).stdout.strip().split()
            return (int(parts[0]), int(parts[1]), int(parts[2]), parts[3])

        self.assertEqual(dims(), (120, 16, 36, "side"))

        # Rapid tiling-style resize bursts within side layout must never bloat
        # the sidebar past the configured width.
        for width, height in ((180, 50), (90, 50), (180, 25), (120, 36)):
            self.tmux(self.outer, "resize-window", "-t", "harness", "-x", str(width), "-y", str(height))
            deadline = time.time() + 5.0
            seen = False
            while time.time() < deadline:
                win_w, pane_w, pane_h, layout = dims()
                if win_w == width and pane_h == height:
                    self.assertEqual(layout, "side")
                    self.assertEqual(
                        pane_w, 16,
                        f"sidebar bloated to {pane_w} cols on resize to {width}x{height}",
                    )
                    seen = True
                    break
                time.sleep(0.01)
            self.assertTrue(seen, f"timed out waiting for {width}x{height}")

        # Crossing side -> top switches layout cleanly.
        self.tmux(self.outer, "resize-window", "-t", "harness", "-x", "40", "-y", "24")
        self.wait_for(lambda: dims() == (40, 40, 1, "top"))
        self.wait_for(lambda: "workspace-long-folder-name" not in self.screen().splitlines()[0])

        # Widening within top layout redraws immediately via SIGWINCH (without
        # waiting for the 10s MBX_UI_REFRESH poll).
        self.tmux(self.outer, "resize-window", "-t", "harness", "-x", "75", "-y", "24")
        self.wait_for(lambda: dims() == (75, 75, 1, "top"))
        self.wait_for(
            lambda: "workspace-long-folder-name" in self.screen().splitlines()[0],
            timeout=2.0,
        )

        # Updating width while in top layout must also update the fast-path
        # resize hook so returning to side layout uses the new width immediately.
        res = self.mbx_inner("config", "width", "22")
        self.assertEqual(res.returncode, 0, res.stderr)
        self.tmux(self.outer, "resize-window", "-t", "harness", "-x", "120", "-y", "36")
        self.wait_for(lambda: dims() == (120, 22, 36, "side"))
        self.tmux(self.outer, "resize-window", "-t", "harness", "-x", "180", "-y", "50")
        deadline = time.time() + 5.0
        seen = False
        while time.time() < deadline:
            win_w, pane_w, pane_h, layout = dims()
            if win_w == 180 and pane_h == 50:
                self.assertEqual(layout, "side")
                self.assertEqual(pane_w, 22)
                seen = True
                break
            time.sleep(0.01)
        self.assertTrue(seen)

        # Updating width while in side layout updates both pane and hook live.
        res = self.mbx_inner("config", "width", "12")
        self.assertEqual(res.returncode, 0, res.stderr)
        self.wait_for(lambda: dims() == (180, 12, 50, "side"))
        self.tmux(self.outer, "resize-window", "-t", "harness", "-x", "140", "-y", "40")
        self.wait_for(lambda: dims() == (140, 12, 40, "side"))

        # Updating tabs-below dynamically updates the crossing threshold.
        res = self.mbx_inner("config", "tabs-below", "150")
        self.assertEqual(res.returncode, 0, res.stderr)
        self.wait_for(lambda: dims() == (140, 140, 1, "top"))
        self.tmux(self.outer, "resize-window", "-t", "harness", "-x", "160", "-y", "40")
        self.wait_for(lambda: dims() == (160, 12, 40, "side"))



@unittest.skipUnless(shutil.which("tmux"), "tmux is not installed")
class MbxSnapshotTmuxTest(unittest.TestCase):
    """Saves and restores slots against a real, isolated tmux server."""

    def setUp(self) -> None:
        self.server = tempfile.mkdtemp(prefix="mbxs", dir="/tmp")
        self.home = Path(tempfile.mkdtemp(prefix="mbxh"))
        self.state = self.home / "state"
        self.addCleanup(self.cleanup)

    def cleanup(self) -> None:
        self.run_cmd(["tmux", "kill-server"], check=False)
        shutil.rmtree(self.server, ignore_errors=True)
        shutil.rmtree(self.home, ignore_errors=True)

    def run_cmd(
        self, argv: list[str], check: bool = True
    ) -> subprocess.CompletedProcess[str]:
        env = {k: v for k, v in os.environ.items() if k != "TMUX"}
        env.update(
            TMUX_TMPDIR=self.server, HOME=str(self.home),
            XDG_STATE_HOME=str(self.state), MBX_SAVE_SECONDS="1",
            XDG_CONFIG_HOME=str(self.home / "config"),
        )
        return subprocess.run(
            argv, check=check, capture_output=True, text=True, env=env
        )

    def wait_for(self, predicate, timeout: float = 5.0) -> None:
        deadline = time.time() + timeout
        while time.time() < deadline:
            if predicate():
                return
            time.sleep(0.1)
        self.fail("timed out")

    def test_save_from_minimal_shell_keeps_slot_directory(self) -> None:
        project = self.home / "sample folder"
        project.mkdir()
        self.run_cmd(["tmux", "new-session", "-d", "-s", "mbx-a",
                      "-c", str(project)])
        self.run_cmd(["env", "LC_ALL=C", "LANG=C", str(MBX), "save"])
        row = (self.state / "mobailmux" / "slots.tsv").read_text()
        self.assertEqual(row, f"a\t{project.resolve()}\t\n")

    def test_snapshot_keeps_codex_scope_and_ignores_flags_in_prompt(self) -> None:
        project = self.home / "project"
        project.mkdir()
        # A harmless process whose argv looks like Codex to the slot scanner.
        (self.home / "codex.py").write_text(
            "import time\nopen('ready', 'w').close()\ntime.sleep(600)\n"
        )
        fake = self.home / "codex"
        fake.write_text(
            "#!/bin/bash\n"
            "exec -a node python3 \"$HOME/codex.py\" --profile project "
            "--sandbox workspace-write -a never 'explain --yolo'\n"
        )
        fake.chmod(0o700)
        self.run_cmd(["tmux", "new-session", "-d", "-s", "mbx-a",
                      "-c", str(project)])
        self.run_cmd(["tmux", "send-keys", "-t", "mbx-a", str(fake), "Enter"])
        self.wait_for(lambda: (project / "ready").exists())
        self.run_cmd([str(MBX), "save"])
        row = (self.state / "mobailmux" / "slots.tsv").read_text()
        self.assertIn("codex --profile project --sandbox workspace-write -a never resume", row)
        self.assertNotIn("--yolo", row)

    def test_restore_never_resumes_an_agent_in_a_fallback_directory(self) -> None:
        snapshot = self.state / "mobailmux" / "slots.tsv"
        snapshot.parent.mkdir(parents=True)
        project = self.home / "removed project"
        snapshot.write_text(f"a\t{project}\tcodex --profile project resume\n")
        result = self.run_cmd([str(MBX), "restore"])
        self.assertIn("Skipped", result.stdout)
        self.assertNotEqual(self.run_cmd(
            ["tmux", "has-session", "-t", "=mbx-a"], check=False
        ).returncode, 0)
        self.assertIn(str(project), snapshot.read_text())

    def test_save_records_agy_session_and_flags(self) -> None:
        project = (self.home / "project").resolve()
        project.mkdir()
        presence = self.home / ".gemini" / "antigravity-cli" / "presence"
        presence.mkdir(parents=True)
        session_id = "22222222-3333-4444-5555-666666666666"
        lock = presence / f"{session_id}.lock"
        fake_agy = self.home / "fake-agy"
        fake_agy.write_text(
            f"cd {project}\n"
            f"exec 9>{lock}\n"
            "exec -a agy tail -f /dev/null\n"
        )
        self.run_cmd(["tmux", "new-session", "-d", "-s", "mbx-a", "-c", str(project)])
        self.run_cmd(["tmux", "send-keys", "-t", "mbx-a", f"bash {fake_agy}", "Enter"])
        self.wait_for(lambda: lock.exists())
        time.sleep(0.3)
        result = self.run_cmd([str(MBX), "save"])
        self.assertEqual(result.returncode, 0, result.stderr)
        snapshot = (self.state / "mobailmux" / "slots.tsv").read_text()
        self.assertEqual(snapshot, f"a\t{project}\tagy --resume {session_id}\n")

        # Verify flag preservation and stopping at the first unrecognized argument.
        flags = self.run_cmd([
            "bash", "-c",
            f'source <(sed \'/^main "\\$@"$/d\' {MBX!s}); '
            'agent_flags agy "agy --dangerously-skip-permissions --yolo --sandbox --model demo-model prompt --extra" 999999',
        ])
        self.assertEqual(flags.returncode, 0, flags.stderr)
        self.assertEqual(
            flags.stdout,
            " --dangerously-skip-permissions --yolo --sandbox --model demo-model",
        )

        # Without a presence lock or resume argument, emit plain agy.
        self.run_cmd(["tmux", "kill-session", "-t", "mbx-a"])
        no_lock = self.home / "fake-agy-nolock"
        no_lock.write_text(f"cd {project}\nexec -a agy tail -f /dev/null\n")
        self.run_cmd(["tmux", "new-session", "-d", "-s", "mbx-a", "-c", str(project)])
        self.run_cmd(["tmux", "send-keys", "-t", "mbx-a", f"bash {no_lock}", "Enter"])
        self.wait_for(lambda: "agy -f /dev/null" in self.run_cmd(
            ["ps", "-A", "-o", "command="]
        ).stdout)
        time.sleep(0.3)
        result = self.run_cmd([str(MBX), "save"])
        self.assertEqual(result.returncode, 0, result.stderr)
        snapshot = (self.state / "mobailmux" / "slots.tsv").read_text()
        self.assertEqual(snapshot, f"a\t{project}\tagy\n")

    def test_save_records_claude_session_and_restore_types_it(self) -> None:
        project = (self.home / "project").resolve()
        project.mkdir()
        sessions = self.home / ".claude" / "sessions"
        sessions.mkdir(parents=True)
        session_id = "11111111-2222-3333-4444-555555555555"
        # A stand-in for Claude Code: registers its pid like the real CLI does.
        fake_claude = self.home / "fake-claude"
        fake_claude.write_text(
            f"cd {project}\n"
            f"printf '{{\"pid\":%s,\"sessionId\":\"{session_id}\",\"cwd\":\"{project}\"}}'"
            f" $$ > {sessions}/$$.json\n"
            "exec -a claude tail -f /dev/null\n"
        )
        self.run_cmd(["tmux", "new-session", "-d", "-s", "mbx-a", "-c", str(self.home)])
        self.run_cmd(["tmux", "new-session", "-d", "-s", "mbx-c", "-c", str(project)])
        self.run_cmd(["tmux", "send-keys", "-t", "mbx-a", f"bash {fake_claude}", "Enter"])
        self.wait_for(lambda: any(sessions.glob("*.json")))
        time.sleep(0.3)

        result = self.run_cmd([str(MBX), "save"])
        self.assertEqual(result.returncode, 0, result.stderr)
        snapshot = (self.state / "mobailmux" / "slots.tsv").read_text()
        self.assertEqual(
            snapshot,
            f"a\t{project}\tclaude --resume {session_id}\n"
            f"c\t{project}\t\n",
        )

        # Simulate a reboot, with a harmless command in place of Claude.
        self.run_cmd(["tmux", "kill-server"])
        (self.state / "mobailmux" / "slots.tsv").write_text(
            f"a\t{project}\techo restored-a\nc\t/missing/dir\t\n"
        )
        result = self.run_cmd([str(MBX), "restore"])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("Restored terminal a", result.stdout)

        def pane(target: str, fmt: str) -> str:
            return self.run_cmd(
                ["tmux", "display-message", "-p", "-t", target, fmt]
            ).stdout.strip()

        self.assertEqual(Path(pane("mbx-a", "#{pane_current_path}")).resolve(), project)
        self.assertEqual(Path(pane("mbx-c", "#{pane_current_path}")).resolve(), self.home.resolve())
        self.wait_for(
            lambda: "restored-a\n" in self.run_cmd(
                ["tmux", "capture-pane", "-p", "-t", "mbx-a"]
            ).stdout
        )

        # The background saver follows the slot to a new folder.
        elsewhere = (self.home / "elsewhere").resolve()
        elsewhere.mkdir()
        self.run_cmd(["tmux", "send-keys", "-t", "mbx-a", f"cd {elsewhere}", "Enter"])
        snapshot_file = self.state / "mobailmux" / "slots.tsv"
        self.wait_for(
            lambda: snapshot_file.read_text().startswith(f"a\t{elsewhere}\t"),
            timeout=8,
        )

        # Restoring again leaves running slots alone.
        result = self.run_cmd([str(MBX), "restore"])
        self.assertIn("already running", result.stdout)


@unittest.skipUnless(
    shutil.which("tmux") and shutil.which("jq"), "tmux or jq is not installed"
)
class MbxAgentsTmuxTest(unittest.TestCase):
    """mbx who, log and peek against a real, isolated tmux server."""

    claude_id = "11111111-2222-3333-4444-555555555555"
    codex_id = "01a0aaaa-bbbb-7ccc-8ddd-eeeeeeeeeeee"
    agy_id = "22222222-3333-4444-5555-666666666666"

    def setUp(self) -> None:
        self.server = tempfile.mkdtemp(prefix="mbxw", dir="/tmp")
        self.home = Path(tempfile.mkdtemp(prefix="mbxh")).resolve()
        self.addCleanup(self.cleanup)
        self.project = self.home / "project"
        self.project.mkdir()

    def cleanup(self) -> None:
        self.run_cmd(["tmux", "kill-server"], check=False)
        shutil.rmtree(self.server, ignore_errors=True)
        shutil.rmtree(self.home, ignore_errors=True)

    def run_cmd(
        self, argv: list[str], check: bool = True
    ) -> subprocess.CompletedProcess[str]:
        drop = {"TMUX", "TMUX_PANE", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "ANTIGRAVITY_HOME"}
        env = {k: v for k, v in os.environ.items() if k not in drop}
        env.update(
            TMUX_TMPDIR=self.server, HOME=str(self.home),
            XDG_STATE_HOME=str(self.home / "state"), TZ="UTC",
            XDG_CONFIG_HOME=str(self.home / "config"),
        )
        return subprocess.run(
            argv, check=check, capture_output=True, text=True, env=env
        )

    def mbx(self, *args: str) -> subprocess.CompletedProcess[str]:
        return self.run_cmd([str(MBX), *args], check=False)

    def wait_for(self, predicate, timeout: float = 5.0) -> None:
        deadline = time.time() + timeout
        while time.time() < deadline:
            if predicate():
                return
            time.sleep(0.1)
        self.fail("timed out")

    def write_jsonl(self, path: Path, rows: list[dict]) -> None:
        path.parent.mkdir(parents=True, exist_ok=True)
        # Compact, like the real CLIs write their transcripts.
        path.write_text(
            "".join(json.dumps(row, separators=(",", ":")) + "\n" for row in rows)
        )

    def start_agents(self) -> None:
        sessions = self.home / ".claude" / "sessions"
        sessions.mkdir(parents=True)
        t = "2026-11-03T09:00:00.000Z"
        self.write_jsonl(
            self.home / ".claude" / "projects" / "-project" / f"{self.claude_id}.jsonl",
            [
                {"type": "user", "timestamp": t, "origin": {"kind": "human"},
                 "message": {"role": "user", "content": "fix the login page"}},
                {"type": "user", "timestamp": t, "isMeta": True,
                 "message": {"role": "user", "content": [
                     {"type": "text", "text": "injected skill text"}]}},
                {"type": "user", "timestamp": t, "isMeta": True,
                 "origin": {"kind": "peer", "name": "other-session",
                            "body": "please check slot b"},
                 "message": {"role": "user", "content": "wrapped peer text"}},
                {"type": "assistant", "timestamp": t, "message": {
                    "role": "assistant", "content": [
                        {"type": "thinking", "thinking": "hidden"},
                        {"type": "text", "text": "Looking at it.\nSecond line."}]}},
                {"type": "assistant", "timestamp": t, "message": {
                    "role": "assistant", "content": [
                        {"type": "tool_use", "name": "Bash",
                         "input": {"command": "git status\ngit diff"}}]}},
                {"type": "user", "timestamp": t, "message": {
                    "role": "user", "content": [
                        {"type": "tool_result", "content": "clean"}]}},
                {"type": "ai-title", "aiTitle": "Login page fix"},
                {"type": "last-prompt", "lastPrompt": "fix the login page"},
            ],
        )
        # Stand-ins for Claude Code and Codex: they register like the real CLIs.
        fake_claude = self.home / "fake-claude"
        fake_claude.write_text(
            f"cd {self.project}\n"
            f"printf '{{\"pid\":%s,\"sessionId\":\"{self.claude_id}\","
            f"\"cwd\":\"{self.project}\",\"name\":\"peer-a\",\"status\":\"idle\"}}'"
            f" $$ > {sessions}/$$.json\n"
            "exec -a claude tail -f /dev/null\n"
        )
        rollout = (
            self.home / ".codex" / "sessions" / "2026" / "11" / "03"
            / f"rollout-2026-11-03T09-00-00-{self.codex_id}.jsonl"
        )
        self.write_jsonl(
            rollout,
            [
                {"type": "session_meta", "payload": {"cwd": str(self.project)}},
                {"type": "event_msg", "timestamp": t, "payload": {
                    "type": "item_completed", "item": {
                        "type": "UserMessage",
                        "content": [{"type": "text", "text": "update the docs"}]}}},
                {"type": "event_msg", "timestamp": t, "payload": {
                    "type": "item_completed", "item": {
                        "type": "CommandExecution",
                        "command": ["/bin/bash", "-lc", "ls docs"]}}},
                {"type": "event_msg", "timestamp": t, "payload": {
                    "type": "item_completed", "item": {
                        "type": "AgentMessage",
                        "content": [{"type": "Text", "text": "Docs updated."}]}}},
            ],
        )
        self.write_jsonl(
            self.home / ".codex" / "session_index.jsonl",
            [{"id": self.codex_id, "thread_name": "Docs refresh"}],
        )
        self.run_cmd(["tmux", "new-session", "-d", "-s", "mbx-a", "-c", str(self.home)])
        self.run_cmd(["tmux", "new-session", "-d", "-s", "mbx-b", "-c", str(self.home)])
        self.run_cmd(["tmux", "new-session", "-d", "-s", "mbx-c", "-c", str(self.home)])
        self.run_cmd(["tmux", "send-keys", "-t", "mbx-a", f"bash {fake_claude}", "Enter"])
        # A child of the slot's shell, as a real Codex is.
        self.run_cmd([
            "tmux", "send-keys", "-t", "mbx-b",
            f"bash -c \"exec -a codex bash -c 'sleep 600; :' x resume {self.codex_id}\"",
            "Enter",
        ])
        self.run_cmd(["tmux", "send-keys", "-t", "mbx-c", "echo hello-from-c", "Enter"])
        self.wait_for(lambda: any(sessions.glob("*.json")))
        self.wait_for(lambda: f"resume {self.codex_id}" in self.run_cmd(
            ["ps", "-A", "-o", "command="]
        ).stdout)
        time.sleep(0.3)

    def test_who_does_not_assign_an_unrelated_held_thread(self) -> None:
        locks = self.home / ".codex" / "thread-writer-locks"
        locks.mkdir(parents=True)
        self.run_cmd(["tmux", "new-session", "-d", "-s", "mbx-a", "-c", str(self.home)])
        self.run_cmd([
            "tmux", "send-keys", "-t", "mbx-a",
            "bash -c \"exec -a codex bash -c 'sleep 600; :'\"", "Enter",
        ])
        self.wait_for(lambda: any(
            row.get("agent") == "codex" for row in json.loads(self.mbx("who", "--format", "json").stdout)
        ))
        with (locks / f"{self.codex_id}.lock").open("w"):
            result = self.mbx("who", "a", "--format", "json")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIsNone(json.loads(result.stdout)[0]["session_id"])

    def test_who_names_each_agent_and_what_it_works_on(self) -> None:
        self.start_agents()
        result = self.mbx("who", "--format", "json")
        self.assertEqual(result.returncode, 0, result.stderr)
        slots = {row["slot"]: row for row in json.loads(result.stdout)}
        self.assertEqual(sorted(slots), ["a", "b", "c"])

        a = slots["a"]
        self.assertEqual(a["agent"], "claude")
        self.assertEqual(a["name"], "peer-a")
        self.assertEqual(a["state"], "idle")
        self.assertEqual(a["session_id"], self.claude_id)
        self.assertEqual(a["title"], "Login page fix")
        self.assertEqual(a["last_prompt"], "fix the login page")
        self.assertEqual(a["folder"], str(self.project))
        self.assertFalse(a["you"])

        b = slots["b"]
        self.assertEqual(b["agent"], "codex")
        self.assertIsNone(b["name"])
        self.assertEqual(b["session_id"], self.codex_id)
        self.assertEqual(b["title"], "Docs refresh")
        self.assertEqual(b["last_prompt"], "update the docs")
        self.assertEqual(b["folder"], str(self.project))

        c = slots["c"]
        self.assertIsNone(c["agent"])
        self.assertEqual(c["state"], "done")

        text = self.mbx("who")
        self.assertEqual(text.returncode, 0, text.stderr)
        self.assertRegex(text.stdout, r"(?m)^SLOT\s+STATE\s+PROGRAM\s+NAME\s+FOLDER\s+DOING$")
        self.assertRegex(text.stdout, r"(?m)^a\s+idle\s+claude\s+peer-a\s+~/project\s+Login page fix$")

        empty = self.mbx("who", "h", "--format=json")
        self.assertEqual(json.loads(empty.stdout), [{"slot": "h", "you": False, "state": "empty"}])

    def test_log_reads_the_agents_own_transcript(self) -> None:
        self.start_agents()
        result = self.mbx("log", "a", "--format", "json")
        self.assertEqual(result.returncode, 0, result.stderr)
        log = json.loads(result.stdout)
        self.assertEqual(log["agent"], "claude")
        self.assertEqual(
            [(e["from"], e["kind"]) for e in log["entries"]],
            [("user", "prompt"), ("other-session", "message"),
             ("claude", "text"), ("claude", "tool")],
        )
        self.assertEqual(log["entries"][1]["text"], "please check slot b")
        self.assertNotIn("injected skill text", result.stdout)
        self.assertNotIn("hidden", result.stdout)

        text = self.mbx("log", "a", "-n", "2")
        self.assertEqual(text.returncode, 0, text.stderr)
        self.assertIn("11-03 09:00  claude: Looking at it.\n    Second line.", text.stdout)
        self.assertIn("claude: → Bash: git status …", text.stdout)
        self.assertNotIn("fix the login page", text.stdout)

        codex_result = self.mbx("log", "b", "--format", "json")
        self.assertEqual(codex_result.returncode, 0, codex_result.stderr)
        codex = json.loads(codex_result.stdout)
        self.assertEqual(
            [(e["from"], e["kind"], e["text"]) for e in codex["entries"]],
            [("user", "prompt", "update the docs"), ("codex", "tool", "ls docs"),
             ("codex", "text", "Docs updated.")],
        )

        shell = self.mbx("log", "c")
        self.assertNotEqual(shell.returncode, 0)
        self.assertIn("mbx peek c", shell.stderr)

    def test_agy_who_and_log_read_lock_and_transcript(self) -> None:
        agy_home = self.home / ".gemini" / "antigravity-cli"
        presence = agy_home / "presence"
        presence.mkdir(parents=True)
        lock = presence / f"{self.agy_id}.lock"
        transcript = agy_home / "brain" / self.agy_id / ".system_generated" / "logs" / "transcript.jsonl"
        t = "2026-12-24T22:00:00Z"
        self.write_jsonl(
            transcript,
            [
                {"step_index": 0, "type": "USER_INPUT", "created_at": t,
                 "content": "<USER_REQUEST>\ninspect the router\n</USER_REQUEST>\n<ADDITIONAL_METADATA>meta</ADDITIONAL_METADATA>"},
                {"step_index": 1, "type": "PLANNER_RESPONSE", "created_at": t,
                 "content": "", "thinking": "hidden",
                 "tool_calls": [
                     {"name": "read_file", "args": {"Path": json.dumps(str(self.project / "README.md"))}},
                     {"name": "invoke_subagent", "args": {"Model": '"inherit"', "Role": '"Verifier"'}},
                     {"name": "run_command", "args": json.dumps({"CommandLine": "git status\ngit diff"})},
                 ]},
                {"step_index": 2, "type": "USER_INPUT", "created_at": t,
                 "content": "<USER_REQUEST>\nsummarize findings\n</USER_REQUEST>"},
                {"step_index": 3, "type": "PLANNER_RESPONSE", "created_at": t,
                 "content": "Router is healthy.\nNo drops."},
            ],
        )
        fake_agy = self.home / "fake-agy"
        fake_agy.write_text(
            f"cd {self.project}\n"
            f"exec 9>{lock}\n"
            "exec -a agy bash -c 'sleep 600; :' _ --dangerously-skip-permissions\n"
        )
        self.run_cmd(["tmux", "new-session", "-d", "-s", "mbx-d", "-c", str(self.project)])
        self.run_cmd(["tmux", "send-keys", "-t", "mbx-d", f"bash {fake_agy}", "Enter"])
        self.wait_for(lambda: lock.exists())
        time.sleep(0.3)

        who_json = self.mbx("who", "d", "--format", "json")
        self.assertEqual(who_json.returncode, 0, who_json.stderr)
        row = json.loads(who_json.stdout)[0]
        self.assertEqual(row["agent"], "agy")
        self.assertEqual(row["session_id"], self.agy_id)
        self.assertEqual(row["title"], "inspect the router")
        self.assertEqual(row["last_prompt"], "summarize findings")
        self.assertEqual(row["transcript"], str(transcript))
        self.assertEqual(row["folder"], str(self.project))

        who_text = self.mbx("who", "d")
        self.assertEqual(who_text.returncode, 0, who_text.stderr)
        self.assertRegex(who_text.stdout, r"(?m)^d\s+\w+\s+agy\s+-\s+~/project\s+inspect the router$")

        # With conversation_summaries.db present, prefer its short title and
        # fall back to the first USER_INPUT prompt when the row is missing or empty.
        summaries_db = agy_home / "conversation_summaries.db"
        conn = sqlite3.connect(summaries_db)
        conn.execute("PRAGMA journal_mode=WAL")
        conn.execute("CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY)")
        conn.commit()
        conn.close()
        old_schema = self.mbx("who", "d", "--format", "json")
        self.assertEqual(old_schema.returncode, 0, old_schema.stderr)
        self.assertEqual(old_schema.stderr, "")
        self.assertEqual(json.loads(old_schema.stdout)[0]["title"], "inspect the router")

        conn = sqlite3.connect(summaries_db)
        conn.execute("DROP TABLE conversation_summaries")
        conn.execute("CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT)")
        conn.commit()
        missing_row = self.mbx("who", "d", "--format", "json")
        self.assertEqual(missing_row.returncode, 0, missing_row.stderr)
        self.assertEqual(missing_row.stderr, "")
        self.assertEqual(json.loads(missing_row.stdout)[0]["title"], "inspect the router")

        conn.execute("INSERT INTO conversation_summaries VALUES (?, ?)", (self.agy_id, ""))
        conn.commit()
        empty_title = self.mbx("who", "d", "--format", "json")
        self.assertEqual(empty_title.returncode, 0, empty_title.stderr)
        self.assertEqual(empty_title.stderr, "")
        self.assertEqual(json.loads(empty_title.stdout)[0]["title"], "inspect the router")

        conn.execute(
            "UPDATE conversation_summaries SET title = ? WHERE conversation_id = ?",
            ('Router "health" check', self.agy_id),
        )
        conn.commit()
        conn.close()
        db_who_json = self.mbx("who", "d", "--format", "json")
        self.assertEqual(db_who_json.returncode, 0, db_who_json.stderr)
        self.assertEqual(db_who_json.stderr, "")
        db_row = json.loads(db_who_json.stdout)[0]
        self.assertEqual(db_row["title"], 'Router "health" check')
        self.assertEqual(db_row["last_prompt"], "summarize findings")

        db_who_text = self.mbx("who", "d")
        self.assertEqual(db_who_text.returncode, 0, db_who_text.stderr)
        self.assertRegex(db_who_text.stdout, r'(?m)^d\s+\w+\s+agy\s+-\s+~/project\s+Router "health" check$')

        log_json = self.mbx("log", "d", "--format", "json")
        self.assertEqual(log_json.returncode, 0, log_json.stderr)
        log = json.loads(log_json.stdout)
        self.assertEqual(log["agent"], "agy")
        self.assertEqual(
            [(e["from"], e["kind"], e["text"]) for e in log["entries"]],
            [
                ("user", "prompt", "inspect the router"),
                ("agy", "tool", str(self.project / "README.md")),
                ("agy", "tool", '{"Model":"inherit","Role":"Verifier"}'),
                ("agy", "tool", "git status\ngit diff"),
                ("user", "prompt", "summarize findings"),
                ("agy", "text", "Router is healthy.\nNo drops."),
            ],
        )
        self.assertNotIn("USER_REQUEST", log_json.stdout)
        self.assertNotIn("hidden", log_json.stdout)
        self.assertNotIn('\\"inherit\\"', log["entries"][2]["text"])

        log_text_all = self.mbx("log", "d")
        self.assertEqual(log_text_all.returncode, 0, log_text_all.stderr)
        self.assertIn('agy: → invoke_subagent: {"Model":"inherit","Role":"Verifier"}', log_text_all.stdout)
        self.assertNotIn('\\"inherit\\"', log_text_all.stdout)

        log_text = self.mbx("log", "d", "-n", "3")
        self.assertEqual(log_text.returncode, 0, log_text.stderr)
        self.assertIn("agy: → run_command: git status …", log_text.stdout)
        self.assertIn("12-24 22:00  agy: Router is healthy.\n    No drops.", log_text.stdout)
        self.assertNotIn("inspect the router", log_text.stdout)

    def test_peek_prints_the_screen_as_text(self) -> None:
        self.start_agents()
        self.wait_for(lambda: "hello-from-c\n" in self.mbx("peek", "c").stdout)
        last = self.mbx("peek", "c", "-n", "1")
        self.assertEqual(last.returncode, 0, last.stderr)
        self.assertEqual(len(last.stdout.splitlines()), 1)
        screen = json.loads(self.mbx("peek", "c", "--format", "json").stdout)
        self.assertEqual(screen["slot"], "c")
        self.assertIn("hello-from-c", screen["screen"])

        missing = self.mbx("peek", "h")
        self.assertNotEqual(missing.returncode, 0)
        self.assertIn("terminal h is empty", missing.stderr)

    def test_views_refuse_bad_arguments(self) -> None:
        for args, message in [
            (("log",), "log needs a slot"),
            (("peek",), "peek needs a slot"),
            (("who", "-n", "3"), "who does not take -n"),
            (("who", "--format", "yaml"), "--format must be json or text"),
            (("log", "a", "-n", "0"), "-n needs a positive number"),
            (("log", "k"), "expected a through j"),
            (("who", "a", "b"), "who accepts one slot"),
            (("peek", "a", "--follow"), "unknown option: --follow"),
        ]:
            result = self.mbx(*args)
            self.assertNotEqual(result.returncode, 0, args)
            self.assertIn(message, result.stderr, args)


FAKE_SUDO = """#!/bin/sh
printf 'sudo' >> "$MBX_SUDO_LOG"
for word in "$@"; do printf ' [%s]' "$word" >> "$MBX_SUDO_LOG"; done
printf '\\n' >> "$MBX_SUDO_LOG"
"""


class MbxAgentUserTest(unittest.TestCase):
    """mbx agent: an agent run as another account, in the folder it sees."""

    def setUp(self) -> None:
        self.root = Path(tempfile.mkdtemp(prefix="mbxa")).resolve()
        self.addCleanup(shutil.rmtree, self.root, True)
        self.bin = self.root / "bin"
        self.bin.mkdir()
        sudo = self.bin / "sudo"
        sudo.write_text(FAKE_SUDO)
        sudo.chmod(0o755)
        self.log = self.root / "sudo.log"
        self.log.touch()
        # The owner's checkouts, and a stand-in for the bind mount of them
        # (a link is the same folder to test -ef, as a bind mount is).
        self.checkouts = self.root / "home" / "Documents" / "code"
        (self.checkouts / "proj" / "sub").mkdir(parents=True)
        self.shares = self.root / "srv-agents"
        self.shares.mkdir()
        (self.shares / "code").symlink_to(self.checkouts)

    def mbx(self, *args: str, cwd: Path, **env: str) -> subprocess.CompletedProcess[str]:
        environment = {k: v for k, v in os.environ.items() if not k.startswith("MBX_")}
        environment.update(
            PATH=f"{self.bin}{os.pathsep}{os.environ['PATH']}",
            MBX_SUDO_LOG=str(self.log),
            XDG_CONFIG_HOME=str(self.root / "config"),
            MBX_AGENT_ROOT=str(self.shares),
            **env,
        )
        return subprocess.run(
            [str(MBX), *args], capture_output=True, text=True, env=environment, cwd=cwd, check=False
        )

    def test_without_an_agent_user_the_program_just_runs(self) -> None:
        result = self.mbx("agent", "echo", "hello there", cwd=self.checkouts / "proj")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, "hello there\n")
        self.assertEqual(self.log.read_text(), "")

    def test_the_agent_runs_as_the_account_in_the_shared_folder(self) -> None:
        result = self.mbx(
            "agent", "claude", "--resume", "x y",
            cwd=self.checkouts / "proj" / "sub", MBX_AGENT_USER="lmagent",
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        line = self.log.read_text()
        self.assertTrue(line.startswith("sudo [-u] [lmagent] [-H] [--] [bash] [-lc] ["), line)
        self.assertIn(f"[mbx-agent] [{self.shares}/code/proj/sub] [claude] [--resume] [x y]", line)

        # Already in the shared folder: it stays.
        self.log.write_text("")
        result = self.mbx("agent", "codex", cwd=self.shares / "code" / "proj", MBX_AGENT_USER="lmagent")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(f"[mbx-agent] [{self.shares}/code/proj] [codex]", self.log.read_text())

    def test_a_folder_the_account_does_not_reach_is_refused(self) -> None:
        elsewhere = self.root / "home" / "private"
        elsewhere.mkdir()
        result = self.mbx("agent", "claude", cwd=elsewhere, MBX_AGENT_USER="lmagent")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("is not shared with lmagent", result.stderr)
        self.assertEqual(self.log.read_text(), "")
        result = self.mbx("agent", cwd=self.checkouts, MBX_AGENT_USER="lmagent")
        self.assertIn("agent needs a program", result.stderr)

    def test_the_settings_refuse_odd_values(self) -> None:
        config = self.root / "config" / "mobailmux" / "config"
        result = self.mbx("config", "agent-user", "lmagent", cwd=self.root)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("agent-user=lmagent", config.read_text())
        for args, message in (
            (("agent-user", "Bad Name"), "agent-user must be none or an account name"),
            (("agent-user", "x;id"), "agent-user must be none or an account name"),
            (("agent-root", "relative"), "agent-root must be an absolute folder"),
            (("agent-root", "/srv/../etc"), "agent-root must be an absolute folder"),
        ):
            result = self.mbx("config", *args, cwd=self.root)
            self.assertNotEqual(result.returncode, 0, args)
            self.assertIn(message, result.stderr, args)


@unittest.skipUnless(shutil.which("tmux"), "tmux is not installed")
class MbxAgentUserSnapshotTest(MbxSnapshotTmuxTest):
    """An agent running as another account comes back through mbx agent."""

    # The parent's own test runs once, in the parent.
    test_save_records_claude_session_and_restore_types_it = None
    test_save_records_agy_session_and_flags = None
    test_restore_never_resumes_an_agent_in_a_fallback_directory = None
    test_snapshot_keeps_codex_scope_and_ignores_flags_in_prompt = None
    test_save_from_minimal_shell_keeps_slot_directory = None

    def test_an_agent_of_another_account_is_saved_with_mbx_agent(self) -> None:
        project = (self.home / "project").resolve()
        project.mkdir()
        agent_home = self.home / "agent-home"
        sessions = agent_home / ".claude" / "sessions"
        sessions.mkdir(parents=True)
        session_id = "11111111-2222-3333-4444-555555555555"
        # Every process answers as uid 4242, whose home is agent_home.
        fake_bin = self.home / "bin"
        fake_bin.mkdir()
        (fake_bin / "ps").write_text(
            '#!/bin/sh\n[ "$1 $2" = "-o uid=" ] && { echo 4242; exit 0; }\nexec /bin/ps "$@"\n'
        )
        (fake_bin / "getent").write_text(
            f'#!/bin/sh\n[ "$1 $2" = "passwd 4242" ] && echo "agent:x:4242:4242::{agent_home}:/bin/bash"\n'
        )
        for name in ("ps", "getent"):
            (fake_bin / name).chmod(0o755)
        fake_claude = self.home / "fake-claude"
        fake_claude.write_text(
            f"cd {project}\n"
            f"printf '{{\"pid\":%s,\"sessionId\":\"{session_id}\",\"cwd\":\"{project}\"}}'"
            f" $$ > {sessions}/$$.json\n"
            "exec -a claude tail -f /dev/null\n"
        )
        self.run_cmd(["tmux", "new-session", "-d", "-s", "mbx-a", "-c", str(self.home)])
        self.run_cmd(["tmux", "send-keys", "-t", "mbx-a", f"bash {fake_claude}", "Enter"])
        self.wait_for(lambda: any(sessions.glob("*.json")))
        time.sleep(0.3)
        env_path = f"{fake_bin}{os.pathsep}{os.environ['PATH']}"
        result = self.run_cmd(["env", f"PATH={env_path}", str(MBX), "save"])
        self.assertEqual(result.returncode, 0, result.stderr)
        snapshot = (self.state / "mobailmux" / "slots.tsv").read_text()
        self.assertEqual(snapshot, f"a\t{project}\tmbx agent claude --resume {session_id}\n")


class MbxInstallAppTest(unittest.TestCase):
    def run_mbx(self, *args: str, env_extra: dict[str, str] | None = None) -> subprocess.CompletedProcess[str]:
        env = os.environ.copy()
        if env_extra:
            env.update(env_extra)
        return subprocess.run(
            [str(MBX), *args],
            env=env,
            text=True,
            capture_output=True,
            check=False,
        )

    def test_install_app_macos_dry_run_install_and_remove(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            app_dir = Path(tmp) / "Apps"
            env = {"MBX_INSTALL_OS": "Darwin", "PATH": "/usr/bin:/bin"}
            url = "https://example.ts.net:8462/"

            dry = self.run_mbx("install-app", url, "--dir", str(app_dir), "--dry-run", env_extra=env)
            self.assertEqual(dry.returncode, 0, dry.stderr)
            self.assertFalse((app_dir / "Mobailmux.app").exists())

            inst = self.run_mbx("install-app", url, "--dir", str(app_dir), env_extra=env)
            self.assertEqual(inst.returncode, 0, inst.stderr)
            app = app_dir / "Mobailmux.app"
            plist = app / "Contents" / "Info.plist"
            launcher = app / "Contents" / "MacOS" / "Mobailmux"
            self.assertTrue(plist.is_file())
            self.assertTrue(launcher.is_file())
            self.assertTrue(os.access(launcher, os.X_OK))
            self.assertIn("<string>Mobailmux</string>", plist.read_text())
            launcher_text = launcher.read_text()
            self.assertIn(f"URL='{url}'", launcher_text)
            self.assertIn('exec open -na "$BRAVE_APP" --args --app="$URL"', launcher_text)
            self.assertNotIn('exec "$BRAVE"', launcher_text)
            syntax = subprocess.run(["sh", "-n", str(launcher)], text=True, capture_output=True, check=False)
            self.assertEqual(syntax.returncode, 0, syntax.stderr)

            rem = self.run_mbx("install-app", "--remove", "--dir", str(app_dir), env_extra=env)
            self.assertEqual(rem.returncode, 0, rem.stderr)
            self.assertFalse(app.exists())

    def test_install_app_linux_and_rejects_bad_inputs(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            app_dir = Path(tmp) / "apps"
            env = {"MBX_INSTALL_OS": "Linux"}
            url = "https://example.ts.net:8462/"

            inst = self.run_mbx("install-app", url, "--dir", str(app_dir), env_extra=env)
            self.assertEqual(inst.returncode, 0, inst.stderr)
            desktop = app_dir / "mobailmux.desktop"
            self.assertTrue(desktop.is_file())
            self.assertIn(f"Exec=xdg-open {url}", desktop.read_text())

            rem = self.run_mbx("install-app", "--remove", "--dir", str(app_dir), env_extra=env)
            self.assertEqual(rem.returncode, 0, rem.stderr)
            self.assertFalse(desktop.exists())

            for bad_args in (
                ("install-app", "javascript:alert(1)", "--dir", str(app_dir)),
                ("install-app", "https://example.com/';rm -rf /", "--dir", str(app_dir)),
                ("install-app", url, "--name", "../bad", "--dir", str(app_dir)),
                ("install-app", "--dir", str(app_dir)),
            ):
                res = self.run_mbx(*bad_args, env_extra=env)
                self.assertNotEqual(res.returncode, 0, bad_args)

    def test_consult_delegates_to_mbx_web(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            fake_web = Path(tmp) / "fake-mbx-web"
            fake_web.write_text("#!/bin/sh\nprintf 'ARGS:%s\\n' \"$*\"\n")
            fake_web.chmod(0o755)
            res = self.run_mbx(
                "consult", "--dry-run", "--agents", "grok,codex", "Review web/",
                env_extra={"MBX_WEB_BIN": str(fake_web)},
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertIn("ARGS:consult --dry-run --agents grok,codex Review web/", res.stdout)


if __name__ == "__main__":
    unittest.main()
