"""Write two user LaunchAgent files for review. Never install or start them."""
import os
from pathlib import Path
import plistlib
import sys


def agents(binary, home):
    paths = (Path("/usr/bin"), Path("/bin"), Path("/opt/homebrew/bin"),
             Path("/usr/local/bin"), Path("/Applications/Docker.app/Contents/Resources/bin"),
             Path("/Applications/OrbStack.app/Contents/MacOS/xbin"), home / ".orbstack/bin")
    env = {"PATH": os.pathsep.join(str(path) for path in paths if path.is_dir())}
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


def generate(binary, output):
    if os.geteuid() == 0 or "SUDO_USER" in os.environ:
        sys.exit("Run as the login user without sudo")
    # Keep Homebrew's stable link across upgrades and Cellar cleanups.
    if not binary.is_absolute() or not binary.is_file() or not os.access(binary, os.X_OK):
        sys.exit("Expected an absolute path to an executable Freshen binary")
    output.mkdir(mode=0o700)
    directory = os.open(output, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        for name, settings in agents(binary, Path.home()):
            fd = os.open(name + ".plist", os.O_WRONLY | os.O_CREAT | os.O_EXCL,
                         0o600, dir_fd=directory)
            with os.fdopen(fd, "wb") as stream:
                plistlib.dump(settings, stream)
    finally:
        os.close(directory)


if __name__ == "__main__":
    if len(sys.argv) != 3:
        sys.exit("Usage: python3 scripts/fleet-launchd.py /absolute/path/to/freshen new-directory")
    generate(Path(sys.argv[1]), Path(sys.argv[2]))
