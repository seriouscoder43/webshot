{
  pkgs,
  config,
  inputs,
  ...
}: let
  go = import ./go.nix {inherit pkgs inputs;};
  lib = pkgs.lib;
  task = exec: {
    cwd = config.devenv.root;
    inherit exec;
  };
  build = ''
    set -euo pipefail
    mkdir -p build/bin
    go build -trimpath -tags netgo,osusergo -o build/bin/ ./cmd/...
    for bin in build/bin/*; do
      if readelf -l "$bin" | grep -q INTERP || readelf -d "$bin" | grep -q NEEDED; then
        echo "dynamic dependency in $bin" >&2; exit 1
      fi
    done
    ln -sfnT ${go.assets} build/assets
    ln -sfnT ${go.browserClosure}/store-paths build/browser-closure
  '';
  runtime = "build/bin/webshot-runtime";
  state = mode:
    if mode == "dev"
    then "/tmp/webshot/dev"
    else "/tmp/webshot/prodlike";
  args = mode: "--state ${state mode} --config config/${mode}.toml";
  up = mode: "${runtime} up ${args mode} --fontconfig ${go.fontconfig}";
  down = mode: "${runtime} down --state ${state mode}";
  test = failfast: ''
    ${build}
    test -z "$(gofmt -l cmd internal integration sql/embed.go)"
    go vet ./...
    CGO_ENABLED=1 go test -race -count=1 ./...
    CGO_ENABLED=1 go test -race -tags integration -count=1 -parallel=4 ${lib.optionalString failfast "-failfast"} ./integration
    cleanup() { ${down "dev"}; }
    trap cleanup EXIT
    ${up "dev"} --infra-only
    CGO_ENABLED=1 go test -race -tags integration,browserintegration -count=1 -parallel=2 ${lib.optionalString failfast "-failfast"} ./integration -run TestBrowser -browser-config /tmp/webshot/dev/config.toml
  '';
in {
  tasks =
    {
      "proj:devBuild" = task build;
      "proj:prodlikeBuild" = task build;
      "proj:check" = task ''
        set -euo pipefail
        test -z "$(gofmt -l cmd internal integration sql/embed.go)"
        go vet ./...
        CGO_ENABLED=1 go test -race ./...
      '';
      "proj:generate" = task "go generate ./internal/api";
      "proj:devTest" = task (test false);
      "proj:devTestFailFast" = task (test true);
    }
    // lib.foldl' (out: mode:
      out
      // {
        "proj:${mode}Up" = task ''          ${build}
                exec ${up mode}
        '';
        "proj:${mode}Down" = task (down mode);
        "proj:${mode}Status" = (task "${runtime} status --state ${state mode}") // {showOutput = true;};
        "proj:${mode}Logs" = (task "${runtime} logs --state ${state mode}") // {showOutput = true;};
        "proj:${mode}DbMigrate" = task "${runtime} migrate ${args mode}";
        "proj:${mode}DbBaseline" = task "${runtime} baseline ${args mode}";
      }) {} ["dev" "prodlike"];
}
