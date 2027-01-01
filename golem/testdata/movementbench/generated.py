"""Build a standalone Linux benchmark with bindings baked by the engine being measured."""

import argparse
import json
import os
from pathlib import Path
import subprocess
import tempfile

HERE = Path(__file__).resolve().parent
MODULE = "github.com/demiurgos-hub/golem-engine"


def build(root, mode, output, work, padding):
    def run(*args, cwd=work):
        subprocess.run(args, cwd=cwd, check=True, env={**os.environ, "GOWORK": "off"})

    run("go", "build", "-o", work / "bake", "./cmd/golem-bake", cwd=root)
    (work / "go.mod").write_text(
        f"module movementbench\ngo 1.25.4\nrequire {MODULE} v0.0.0\n"
        + "".join(f"replace {MODULE}{suffix} => {json.dumps(str(root) + suffix)}\n"
                  for suffix in ("", "/golem/collision", "/golem/nav", "/golem/physics3d"))
    )
    (work / "golem.yaml").write_text("""entity_schema: entities
simulation: {dimensions: 3}
proto: {package: movementbench, out: entities.proto}
integrations:
  go-server: {out: server, package: server}
""")
    paced = mode == "paced"
    timed = paced or mode in ("timed", "mixed")
    sampled = timed or mode.endswith("-sampled")
    (work / "entities").mkdir()
    (work / "entities/mover.yaml").write_text(
        "entity: Mover\n" + ("movement_sample: {rotation: {yaw_degrees: yaw}}\n" if sampled else "")
        + ("movement_replication_rate: 20\n" if paced else "")
        + "vars:\n" + "".join(f"  {field}: {{type: float, tag: {i}}}\n"
                              for i, field in enumerate(("a", "health", "c", "d", "yaw"), 1))
        + ("  padding: {type: bytes, tag: 6}\n" if padding else "")
    )
    run(work / "bake")
    generated = "\n".join(f.read_text() for f in (work / "server").glob("*.go"))
    compact = generated.split("func (s *SyncedMover) golem_appendCompactDeltaLocked(", 1)[1].split("\n}", 1)[0]
    if ("pb.PutFloat32(" in compact) == padding:
        raise ValueError("unexpected generated compact encoder for mover schema")
    (work / "server/generated_test.go").write_text((HERE / "generated_test.go").read_text())
    flags = {"clock": not mode.startswith("off"), "timed": timed, "mixed": mode == "mixed",
             "hasPadding": padding, "paced": paced}
    config = "package server\n" + f'import "{MODULE}/golem"\n'
    config += "".join(f"const {k} = {str(v).lower()}\n" for k, v in flags.items())
    rate = "e.SetMovementReplicationRate(hz)" if paced else ""
    config += "func setRate(e *SyncedMover, hz int) { " + rate + " }\n"
    set_padding = "e.SetPadding(p)" if padding else 'panic("rebuild with --oversized-field")'
    config += "func setPadding(e *SyncedMover, p []byte) { " + set_padding + " }\n"
    configure = "cfg.SendMovementSamples=true" if timed else ""
    config += "func configure(cfg *golem.ServerConfig) { " + configure + " }\n"
    (work / "server/config_test.go").write_text(config)
    overlay = {}
    for package, file in (("golem", "driver.go"), ("golem/net", "session.go")):
        source = (HERE / file).read_text()
        if not (root / "golem/movement_rate.go").exists():
            source = "".join(line for line in source.splitlines(True) if "s.replicationTick" not in line)
        if not (root / "golem/net/movement.go").exists():
            if sampled:
                raise ValueError("sampled modes require movement support")
            source = "".join(line for line in source.splitlines(True)
                             if "s.movementBatch" not in line and "s.movement =" not in line
                             and ".movementStep.Store" not in line)
            # Pre-timing engines have no v1 record reader. Their legacy
            # benchmarks only measure packet sizes and never request inspection.
            if file == "session.go":
                source = source.replace(f'"{MODULE}/internal/netwire"', "")
                start = source.index("if record != nil {")
                source = source[:start] + source[source.index("s.packetScratch = p", start):]
        (work / file).write_text(source)
        overlay[str(root / package / "movement_overlay.go")] = str(work / file)
    (work / "overlay.json").write_text(json.dumps({"Replace": overlay}))
    run("go", "mod", "tidy")
    run("go", "test", "-overlay=overlay.json", "-c", "-o", output, "./server")
    run(output, "-test.run=^TestMovementBench")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("engine", type=Path)
    parser.add_argument("mode", choices=("off", "off-sampled", "clock", "clock-sampled", "timed", "mixed", "paced"))
    parser.add_argument("output", type=Path)
    parser.add_argument("--oversized-field", action="store_true", help="include bytes for stream fallback trials")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as temp:
        build(args.engine.resolve(), args.mode, args.output.resolve(), Path(temp), args.oversized_field)
