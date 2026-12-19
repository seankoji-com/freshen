"""Write two user LaunchAgent files for review. Never install or start them."""
import os
from pathlib import Path
import plistlib
import sys


def agents(binary, home):
    env = {"PATH": f"{home}/.orbstack/bin:/Applications/Docker.app/Contents/Resources/bin:"
                   "/Applications/OrbStack.app/Contents/MacOS/xbin:/opt/homebrew/bin:"
                   "/usr/local/bin:/usr/bin:/bin"}
    for key in ("XDG_CONFIG_HOME", "XDG_CACHE_HOME"):
        if os.environ.get(key):
            env[key] = os.environ[key]
    for mode in ("supervise", "refresh"):
        label = "com.fleety." + mode
        log = str(home / "Library" / "Logs" / f"fleety-{mode}.log")
        plan = dict(Label=label, ProgramArguments=[str(binary), "fleet", mode],
                    EnvironmentVariables=env, RunAtLoad=True,
                    StandardOutPath=log, StandardErrorPath=log)
        if mode == "supervise":
            plan.update(KeepAlive=True, ThrottleInterval=30)
        else:
            plan.update(StartInterval=60)
        yield label, plan


if __name__ == "__main__":
    if len(sys.argv) != 3:
        sys.exit("Usage: python3 scripts/fleet-launchd.py /absolute/path/to/freshen new-directory")
    binary, output = map(Path, sys.argv[1:])
    if not binary.is_absolute() or not binary.is_file() or not os.access(binary, os.X_OK):
        sys.exit("Expected an absolute path to an executable Freshen binary")
    output.mkdir(mode=0o700)
    for name, settings in agents(binary, Path.home()):
        with (output / (name + ".plist")).open("xb") as stream:
            plistlib.dump(settings, stream)
