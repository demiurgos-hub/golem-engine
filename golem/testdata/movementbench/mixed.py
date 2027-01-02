"""Compare the original and split movement histories on identical Linux workloads."""
import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

HERE = Path(__file__).resolve().parent
MODULE = "github.com/demiurgos-hub/golem-engine"
FORMATS = {
    "yaw": ("yaw_degrees: yaw", ["yaw"], "e.SetYaw(float32(y))"),
    "euler": ("euler_degrees: [rx, ry, rz]", ["rx", "ry", "rz"], "e.SetRy(float32(y))"),
    "quaternion": ("quaternion: [rx, ry, rz, rw]", ["rx", "ry", "rz", "rw"],
                   "s,c:=math.Sincos(y*math.Pi/360); e.SetRy(float32(s)); e.SetRw(float32(c))"),
}


def run(root, work, mode, old, output):
    env = dict(os.environ, GOWORK="off", GOMAXPROCS="1", DOTNET_TieredCompilation="0")

    def command(*args, cwd=work, capture=False):
        result = subprocess.run(args, cwd=cwd, env=env, text=True, stdout=subprocess.PIPE,
                                stderr=subprocess.STDOUT)
        if result.returncode:
            raise RuntimeError(result.stdout)
        if capture:
            for line in result.stdout.splitlines():
                if line.startswith(("server,", "client,")):
                    print("original" if old else "split", mode, line, sep=",", file=output)

    binding, names, setter = FORMATS[mode]
    (work / "go.mod").write_text(
        f"module movementbench\ngo 1.26.0\nrequire {MODULE} v0.0.0\n" +
        "".join(f"replace {MODULE}{suffix} => {json.dumps(str(root) + suffix)}\n"
                for suffix in ("", "/golem/collision", "/golem/nav", "/golem/physics3d")))
    (work / "golem.yaml").write_text("""entity_schema: entities
simulation: {dimensions: 3}
proto: {package: movementbench, out: entities.proto}
integrations:
  go-server: {out: server, package: server}
  csharp-client: {out: cs, package: Generated}
""")
    (work / "entities").mkdir()
    sample = "[" + ", ".join(names) + ", moving]" if old else "{rotation: {" + binding + "}, state: [moving]}"
    (work / "entities/mover.yaml").write_text(
        "entity: Mover\nmovement_replication_rate: 60\nmovement_sample: " + sample + "\nvars:\n" +
        "".join(f"  {field}: {{type: float, tag: {i}}}\n" for i, field in enumerate(names, 1)) +
        "  moving: {type: bool, tag: 5}\n")
    command("go", "build", "-o", work / "bake", "./cmd/golem-bake", cwd=root)
    command(work / "bake")
    shutil.copy(HERE / "mixed_test.go", work / "server/mixed_test.go")
    (work / "server/rotation_test.go").write_text(
        'package server\nimport "math"\nfunc rotate(e *SyncedMover,y float64){_ = math.Pi; ' + setter + '}\n')
    overlay = {}
    for package, file in (("golem", "driver.go"), ("golem/net", "session.go")):
        source = (HERE / file).read_text()
        if old and file == "session.go":
            source = source.replace("l.addSession(s)", "s.movement = true\n\tl.addSession(s)")
        (work / file).write_text(source)
        overlay[str(root / package / "mixed_overlay.go")] = str(work / file)
    (work / "overlay.json").write_text(json.dumps({"Replace": overlay}))
    command("go", "mod", "tidy")
    command("go", "test", "-overlay=overlay.json", "-c", "-o", "matrix", "./server")
    cs = work / "playback"
    cs.mkdir()
    for name in ("Client/ClientContracts.cs", "Client/MovementInterpolator.cs", "Codec/PbReader.cs", "Codec/PbWriter.cs"):
        shutil.copy(root / "golem-unity/Runtime" / name, cs)
    for name in ("EntitiesPb.cs", "EntityManager.cs", "SyncedMover.cs"):
        shutil.copy(next((work / "cs").rglob(name)), cs)
    shutil.copy(HERE / "MixedPlayback.cs", cs)
    constants = ("ORIGINAL;" if old else "") + mode.upper()
    (cs / "playback.csproj").write_text(
        "<Project Sdk=\"Microsoft.NET.Sdk\"><PropertyGroup><TargetFramework>net8.0</TargetFramework>"
        f"<OutputType>Exe</OutputType><DefineConstants>{constants}</DefineConstants></PropertyGroup></Project>")
    command("dotnet", "build", "playback", "-c", "Release")
    command(work / "matrix", "-test.v", capture=True)
    command("dotnet", "playback/bin/Release/net8.0/playback.dll", capture=True)
    output.flush()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("reference", type=Path)
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    with args.output.open("x") as output:
        for mode in FORMATS:
            for old, root in ((True, args.reference.resolve()), (False, HERE.parents[2])):
                with tempfile.TemporaryDirectory() as temp:
                    run(root, Path(temp), mode, old, output)
