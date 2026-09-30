{
  pkgs,
  config,
  ...
}: let
  task = exec: {
    cwd = config.devenv.root;
    inherit exec;
  };
  modeTasks = mode: {
    "proj:${mode}Build" = task "scripts/build-images.sh";
    "proj:${mode}Up" = task "scripts/kube.sh ${mode} up";
    "proj:${mode}Down" = task "scripts/kube.sh ${mode} down";
    "proj:${mode}Status" = (task "scripts/kube.sh ${mode} status") // {showOutput = true;};
    "proj:${mode}Logs" = (task "scripts/kube.sh ${mode} logs") // {showOutput = true;};
    "proj:${mode}DbMigrate" = task "scripts/kube.sh ${mode} migrate";
  };
in {
  tasks =
    modeTasks "dev"
    // modeTasks "prod"
    // {
      "proj:check" = task ''
        set -euo pipefail
        test -z "$(gofmt -l cmd internal integration sql/embed.go)"
        python3 scripts/check-deployment.py
        go vet ./...
        CGO_ENABLED=1 go test -race ./...
      '';
      "proj:generate" = task "go generate ./internal/api";
      "proj:devTest" = task "scripts/test.sh";
      "proj:devTestFailFast" = task "scripts/test.sh -failfast";
    };
}
