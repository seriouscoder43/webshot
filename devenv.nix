{
  pkgs,
  inputs,
  config,
  ...
}: let
  lib = pkgs.lib;
  pgmigrate = let
    pyPkgs = pkgs.python3Packages;
  in
    pyPkgs.buildPythonApplication {
      name = "pgmigrate";
      pyproject = true;
      "build-system" = with pyPkgs; [setuptools wheel];
      src = inputs.pgmigrateSrc;
      propagatedBuildInputs = with pyPkgs; [
        sqlparse
        psycopg2
        pyyaml
      ];
      # Tests expect a running PostgreSQL instance; disable in build.
      doCheck = false;
    };
  fontconfig = pkgs.makeFontsConf {fontDirectories = [pkgs.dejavu_fonts pkgs.liberation_ttf];};
  assets = pkgs.runCommand "webshot-assets" {} ''
    mkdir -p $out/web_ui/vendor/replaywebpage $out/rapidoc $out/sql
    cp -r ${./web_ui}/. $out/web_ui/
    cp -r ${./schema} $out/schema
    cp -r ${./sql/schema} $out/sql/schema
    cp ${inputs.htmxSrc}/dist/htmx.min.js $out/web_ui/vendor/
    cp ${inputs.htmxJsonEncSrc}/dist/json-enc.min.js $out/web_ui/vendor/
    cp ${inputs.htmxClientSideTemplatesSrc}/dist/client-side-templates.min.js $out/web_ui/vendor/
    cp ${inputs.htmxResponseTargetsSrc}/dist/response-targets.min.js $out/web_ui/vendor/
    cp ${inputs.nunjucksSrc}/browser/nunjucks.min.js $out/web_ui/vendor/
    cp ${inputs.replaywebpageSrc}/{index.html,ui.js,sw.js} $out/web_ui/vendor/replaywebpage/
    cp ${inputs.rapidocSrc}/dist/rapidoc-min.js $out/rapidoc/
  '';
  webshot = pkgs.buildGo127Module {
    pname = "webshot";
    version = "0.1.0";
    src = lib.cleanSourceWith {
      src = ./.;
      filter = path: type: let
        rel = lib.removePrefix (toString ./. + "/") (toString path);
        top = builtins.head (lib.splitString "/" rel);
      in
        builtins.elem top ["cmd" "internal" "go.mod" "go.sum" "sql"];
    };
    vendorHash = "sha256-Z6XtztyhqfXmvgmqnWxIu62Yv3kQ0RakWlnT2G8vraI=";
    subPackages = ["cmd/webshotd" "cmd/captured" "cmd/egressd" "cmd/replayprobe" "cmd/verify-isolation" "cmd/prepare-node"];
    env.CGO_ENABLED = "0";
    tags = ["netgo" "osusergo"];
    ldflags = ["-s" "-w"];
    passthru = {inherit pgmigrate;};
    nativeBuildInputs = [pkgs.binutils];
    postInstall = ''
      for bin in $out/bin/*; do
        if readelf -l "$bin" | grep -q INTERP || readelf -d "$bin" | grep -q NEEDED; then
          echo "dynamic dependency in $bin" >&2
          exit 1
        fi
      done
      mkdir -p $out/share/webshot
      ln -s ${assets} $out/share/webshot/assets
    '';
    meta = {
      platforms = ["x86_64-linux" "aarch64-linux"];
      mainProgram = "webshotd";
    };
  };
  images = let
    compatPackages =
      if pkgs.stdenv.hostPlatform.isx86_64
      then pkgs.pkgsCross.gnu32
      else pkgs.pkgsCross.armv7l-hf-multiplatform;
    compatProbe = compatPackages.buildGo127Module {
      pname = "capture-abi-probe";
      version = "0.1.0";
      src = ./cmd/capture-abi-probe;
      vendorHash = null;
      env.CGO_ENABLED = "0";
    };
    x32Probe = pkgs.runCommand "capture-x32-probe" {nativeBuildInputs = [pkgs.binutils];} ''
      mkdir -p $out/bin
      as ${./deploy/security/probe-x32-amd64.S} -o probe.o
      ld -o $out/bin/capture-x32-probe probe.o
    '';
    binary = name:
      pkgs.runCommand "${name}-root" {} ''
        mkdir -p $out/bin
        cp ${webshot}/bin/${name} $out/bin/${name}
      '';
    image = name: extra:
      pkgs.dockerTools.buildLayeredImage {
        name = "webshot/${name}";
        tag = "local";
        contents = [(binary name) pkgs.cacert] ++ extra;
        config = {
          Entrypoint = ["/bin/${name}"];
          User = "1000:1000";
          WorkingDir = "/work";
          Env = ["PATH=/bin" "HOME=/work" "FONTCONFIG_FILE=${fontconfig}"];
        };
      };
    chromium = pkgs.buildEnv {
      name = "capture-browser-root";
      paths = [pkgs.ungoogled-chromium pkgs.nss.tools];
      pathsToLink = ["/bin"];
    };
    fonts = pkgs.runCommand "capture-fonts" {} ''
      mkdir -p $out/etc/fonts
      ln -s ${fontconfig} $out/etc/fonts/fonts.conf
    '';
    imageAssets = pkgs.runCommand "webshot-assets-root" {} ''
      mkdir -p $out/share
      ln -s ${assets} $out/share/webshot
    '';
    passwd = pkgs.runCommand "webshot-passwd" {} ''
      mkdir -p $out/etc
      echo 'webshot:x:1000:1000:Webshot:/work:/bin/false' > $out/etc/passwd
      echo 'webshot:x:1000:' > $out/etc/group
    '';
    infra = name: contents: entrypoint:
      pkgs.dockerTools.buildLayeredImage {
        name = "webshot/${name}";
        tag = "local";
        contents = contents ++ [passwd pkgs.cacert pkgs.dockerTools.binSh];
        config = {
          Entrypoint = entrypoint;
          User = "1000:1000";
          Env = ["PATH=${pkgs.lib.makeBinPath (contents ++ [pkgs.coreutils])}" "HOME=/work"];
        };
      };
    postgresStart = pkgs.writeShellScript "postgres-start" ''
      set -euo pipefail
      if [ ! -f /data/pg/PG_VERSION ]; then
        ${pkgs.postgresql_18}/bin/initdb -D /data/pg --username=postgres --auth=trust --encoding=UTF8 --locale=C
        printf 'host all all all trust\n' >> /data/pg/pg_hba.conf
      fi
      exec ${pkgs.postgresql_18}/bin/postgres -D /data/pg -h 0.0.0.0 -k /tmp
    '';
  in {
    prepareImage = image "prepare-node" [];
    verifyImage = image "verify-isolation" [];
    webshotdImage = image "webshotd" [imageAssets];
    capturedImage = image "captured" ([chromium fonts compatProbe] ++ lib.optionals pkgs.stdenv.hostPlatform.isx86_64 [x32Probe]);
    replayprobeImage = image "replayprobe" [chromium fonts];
    egressdImage = image "egressd" [];
    postgresImage = infra "postgres" [pkgs.postgresql_18] [postgresStart];
    seaweedfsImage = infra "seaweedfs" [pkgs.seaweedfs] ["${pkgs.seaweedfs}/bin/weed"];
    fixturesImage = infra "fixtures" [pkgs.nginx imageAssets] ["${pkgs.nginx}/bin/nginx" "-c" "/fixtures/nginx.conf" "-g" "daemon off; pid /tmp/nginx.pid;"];
    migrateImage = infra "migrate" [pgmigrate pkgs.postgresql_18 pkgs.python3 imageAssets] ["${pkgs.python3}/bin/python3" "/initialization/migrate.py"];
  };
  namedImages = {
    webshotd = images.webshotdImage;
    captured = images.capturedImage;
    egressd = images.egressdImage;
    "verify-isolation" = images.verifyImage;
    "prepare-node" = images.prepareImage;
    replayprobe = images.replayprobeImage;
    postgres = images.postgresImage;
    seaweedfs = images.seaweedfsImage;
    fixtures = images.fixturesImage;
    migrate = images.migrateImage;
  };
  imageBundle = pkgs.linkFarm "webshot-images" (
    lib.mapAttrsToList (name: path: {
      name = name + ".tar.gz";
      inherit path;
    })
    namedImages
    ++ [
      {
        name = "paths.json";
        path = pkgs.writeText "image-paths.json" (builtins.toJSON (lib.mapAttrs' (name: path: lib.nameValuePair ("outputs.images." + name) (toString path)) images));
      }
    ]
    ++ [
      {
        name = "sources.json";
        path = pkgs.writeText "image-sources.json" (builtins.toJSON (lib.mapAttrs (name: image: {
            archive = toString image;
            tag = builtins.substring 11 32 (toString image);
          })
          namedImages));
      }
    ]
  );
  task = exec: {
    cwd = config.devenv.root;
    exec = "set -euo pipefail\n" + exec;
  };
  dockerCommand = "env -u DOCKER_HOST -u DOCKER_CONTEXT docker --context default";
  compose = dockerCommand + " compose -f deploy/registry/compose.yaml";
  kindCommand = "env -u DOCKER_HOST -u DOCKER_CONTEXT kind";
  skopeoCommand = "skopeo --registries-conf deploy/registry/registries.conf --policy ${pkgs.skopeo}/etc/containers/default-policy.json";
  context = "$(yq -r .kubeContext deploy/values/dev.yaml)";
  cluster = "$(yq -r .name deploy/cluster/kind.yaml)";
  node = "$(yq -r .name deploy/cluster/kind.yaml)-control-plane";
  kubectlCommand = "kubectl --context \"" + context + "\"";
  buildTask = task ''
    mkdir -p build/images build/dev
    exec 9>build/dev/registry.lock
    flock 9
    nix-store --realise ${builtins.unsafeDiscardOutputDependency imageBundle.drvPath} --add-root build/images/result --indirect
    ln -sfn result/paths.json build/images/paths.json
  '';
  publishTasks = lib.mapAttrs' (name: image:
    lib.nameValuePair "proj:devPublish-${name}" ((task ''
        mkdir -p build/dev/published
        exec 9>build/dev/registry.lock
        flock 9
        archive=$(jq -er '."${name}".archive' build/images/result/sources.json)
        tag=$(jq -er '."${name}".tag' build/images/result/sources.json)
        reference="localhost:5001/webshot/${name}:$tag"
        publication="build/dev/published/${name}-$tag.digest"
        status=$(curl -sS -H 'Accept: application/vnd.docker.distribution.manifest.v2+json,application/vnd.oci.image.manifest.v1+json' -o /dev/null -w '%{http_code}' "http://localhost:5001/v2/webshot/${name}/manifests/$tag")
        if [[ $status == 200 && -f $publication ]]; then
          ${skopeoCommand} inspect --no-tags --tls-verify=false --format '{{.Digest}}' "docker://$reference" > build/dev/published/${name}.pending
        elif [[ $status == 200 || $status == 404 ]]; then
          ${skopeoCommand} copy --dest-tls-verify=false --dest-precompute-digests --digestfile build/dev/published/${name}.pending \
            "docker-archive:$archive" "docker://$reference"
        else
          echo "Registry returned HTTP $status for $reference" >&2
          exit 1
        fi
        jq -en --rawfile digest build/dev/published/${name}.pending '$digest | rtrimstr("\n") | test("^sha256:[a-f0-9]{64}$")' >/dev/null
        if [[ -f $publication && $(cat "$publication") != $(cat build/dev/published/${name}.pending) ]]; then
          echo "Immutable publication changed: $reference" >&2
          exit 1
        fi
        cp build/dev/published/${name}.pending "$publication.pending"
        mv "$publication.pending" "$publication"
        mv build/dev/published/${name}.pending build/dev/published/${name}.digest
      '')
      // {
        after = ["proj:devBuild" "proj:devRegistry"];
        wantedBy = [];
      }))
  namedImages;
  digestKey = name: lib.replaceStrings ["-"] ["_"] name;
  digestArgs = lib.concatMapStringsSep " " (name: "--rawfile ${digestKey name} build/dev/published/${name}.digest") (builtins.attrNames namedImages);
  imageValues =
    "{images: {"
    + lib.concatMapStringsSep ", " (
      name:
        builtins.toJSON name
        + ": ("
        + builtins.toJSON "localhost:5001/webshot/${name}@"
        + " + ($"
        + digestKey name
        + " | rtrimstr(\"\\n\")))"
    ) (builtins.attrNames namedImages)
    + "}}";
  modeTasks = mode: {
    "proj:${mode}Build" = buildTask;
    "proj:${mode}Status" =
      (task "helmfile -e ${mode} status")
      // {
        showOutput = true;
        wantedBy = [];
      };
    "proj:${mode}Logs" =
      (task ''
        context=$(helmfile -e ${mode} build | yq -r .kubeContext)
        kubectl --context "$context" -n webshot logs -l program=webshotd --tail=100
        kubectl --context "$context" -n webshot logs -l program=egressd --tail=100
      '')
      // {
        showOutput = true;
        wantedBy = [];
      };
    "proj:${mode}DbMigrate" = (task "helmfile -e ${mode} -l name=initialization sync --include-needs") // {wantedBy = [];};
  };
  cleanTask = apply:
    task ''
      mkdir -p build/dev/cleanup
      exec 9>build/dev/registry.lock
      flock 9
      ${kubectlCommand} get pods -A -o json > build/dev/cleanup/pods.json
      ${dockerCommand} exec "${node}" crictl ps -a -o json > build/dev/cleanup/containers.json
      ${dockerCommand} exec "${node}" crictl images -o json > build/dev/cleanup/node-images.json
      jq -s '.[2].containers as $containers | [.[0].images[],
        (.[1].items[].spec | (.containers[], .initContainers[]?, .ephemeralContainers[]?).image),
        $containers[].imageRef,
        (.[3].images[] | select(. as $image | any($containers[];
          .imageRef == $image.id or (.imageRef as $ref | ($image.repoDigests + $image.repoTags) | index($ref)))) |
          (.repoTags[], .repoDigests[]))] | unique' \
        build/dev/images.yaml build/dev/cleanup/pods.json build/dev/cleanup/containers.json \
        build/dev/cleanup/node-images.json > build/dev/cleanup/protected.json
      : > build/dev/cleanup/registry.jsonl
      ${lib.concatMapStringsSep "\n" (name: ''
        tags=$(curl -fsS http://localhost:5001/v2/webshot/${name}/tags/list | jq -er '.tags[]')
        while IFS= read -r tag; do
          digest=$(${skopeoCommand} inspect --no-tags --tls-verify=false --format '{{.Digest}}' "docker://localhost:5001/webshot/${name}:$tag")
          jq -cn --arg ref "localhost:5001/webshot/${name}@$digest" --arg tag "$tag" '{ref:$ref, tag:$tag}' >> build/dev/cleanup/registry.jsonl
        done <<< "$tags"
      '') (builtins.attrNames namedImages)}
      # Retain every digest with a current build tag, even if it also has older tags.
      jq -s --slurpfile sources build/images/result/sources.json \
        '.[0] + [.[1][] | select(.tag as $tag | [$sources[0][].tag] | index($tag)) | .ref] | unique' \
        build/dev/cleanup/protected.json <(jq -s . build/dev/cleanup/registry.jsonl) > build/dev/cleanup/node-protected.json
      jq -s --slurpfile protected build/dev/cleanup/node-protected.json \
        'map(select(.ref as $ref | ($protected[0] | index($ref)) == null)) | unique_by(.ref)' \
        build/dev/cleanup/registry.jsonl > build/dev/cleanup/obsolete.json
      jq -r '.[].ref' build/dev/cleanup/obsolete.json
      jq -r --slurpfile protected build/dev/cleanup/node-protected.json --slurpfile containers build/dev/cleanup/containers.json \
        '.images[] | select(([.repoTags[], .repoDigests[]] | length > 0) and
          all(.repoTags[], .repoDigests[]; startswith("localhost:5001/webshot/"))) |
          select(.id as $id | all($containers[0].containers[]; .imageRef != $id)) |
          select(all(.repoTags[], .repoDigests[]; . as $ref | ($protected[0] | index($ref)) == null)) | .id' \
        build/dev/cleanup/node-images.json > build/dev/cleanup/node-obsolete.txt
      cat build/dev/cleanup/node-obsolete.txt
      ${
        if apply
        then ''
          jq -r '.[].ref | "docker://" + .' build/dev/cleanup/obsolete.json | xargs -r -n 1 ${skopeoCommand} delete --tls-verify=false
          xargs -r -n 1 ${dockerCommand} exec "${node}" crictl rmi < build/dev/cleanup/node-obsolete.txt
          trap '${compose} up -d registry' EXIT
          ${compose} stop registry
          ${compose} run --rm gc
          ${compose} up -d registry
          trap - EXIT
        ''
        else ''
          echo 'Preview only. Run proj:devCleanApply to remove the listed images.'
        ''
      }
    '';
in {
  outputs = {
    inherit webshot images imageBundle;
    packaging = {inherit pgmigrate assets;};
  };
  packages = with pkgs;
    [
      go_1_27
      gopls
      gcc
      binutils
      python3
      docker
      docker-compose
      skopeo
      crane
      yq-go
      curl
      util-linux
      ripgrep
      postgresql_18
      seaweedfs
      nginx
      ungoogled-chromium
      nss.tools
      kubectl
      kind
      kubernetes-helm
      helmfile
      openssl
      jq
      bash
      coreutils
    ]
    ++ [pgmigrate];
  env.CGO_ENABLED = "0";
  tasks =
    modeTasks "dev"
    // modeTasks "prod"
    // publishTasks
    // {
      "proj:devDocker" =
        (task ''
          test "$(env -u DOCKER_HOST -u DOCKER_CONTEXT docker context show)" = default
          ${dockerCommand} info --format '{{json .SecurityOptions}}' | jq -e 'all(.[]; . != "name=rootless")' >/dev/null
        '')
        // {wantedBy = [];};
      "proj:devCluster" =
        (task ''
          cluster="${cluster}"
          clusters=$(${kindCommand} get clusters)
          if ! rg -qx -- "$cluster" <<< "$clusters"; then
            ${kindCommand} create cluster --config deploy/cluster/kind.yaml
          fi

          nodes=$(${kindCommand} get nodes --name "$cluster")
          if [[ -z $nodes ]]; then
            echo "No nodes found for kind cluster $cluster" >&2
            exit 1
          fi

          while IFS= read -r node; do
            state=$(${dockerCommand} inspect --format '{{.State.Status}}' "$node")
            case "$state" in
              running) ;;
              created|exited)
                echo "Starting kind node $node ($state)"
                ${dockerCommand} start "$node"
                ;;
              *)
                echo "Cannot start kind node $node in state $state" >&2
                exit 1
                ;;
            esac
          done <<< "$nodes"

          echo "Waiting for the API of kind cluster $cluster"
          deadline=$((SECONDS + 120))
          until ${kubectlCommand} --request-timeout=5s get --raw=/readyz; do
            if ((SECONDS >= deadline)); then
              echo "Kind cluster $cluster API did not become ready within 120 seconds" >&2
              exit 1
            fi
            sleep 2
          done
        '')
        // {
          after = ["proj:devDocker"];
          wantedBy = [];
        };
      "proj:devRegistry" =
        (task "${compose} up -d registry\ncurl -fsS --retry 30 --retry-connrefused --retry-delay 1 http://localhost:5001/v2/")
        // {
          after = ["proj:devCluster"];
          wantedBy = [];
        };
      "proj:devPublish" =
        (task ''
          jq -n ${digestArgs} ${lib.escapeShellArg imageValues} > build/dev/images.pending
          mv build/dev/images.pending build/dev/images.yaml
        '')
        // {
          after = builtins.attrNames publishTasks;
          wantedBy = [];
        };
      "proj:devUp" =
        (task "helmfile -e dev sync")
        // {
          after = ["proj:devPublish"];
          wantedBy = [];
        };
      "proj:prodUp" = (task "helmfile -e prod sync") // {wantedBy = [];};
      "proj:devDown" =
        (task "${kindCommand} delete cluster --name \"${cluster}\"")
        // {
          after = ["proj:devDocker"];
          wantedBy = [];
        };
      "proj:prodDown" = task "echo 'Production teardown requires an explicit drained maintenance operation.' >&2\nexit 1";
      "proj:devRegistryDown" = (task "${compose} down") // {wantedBy = [];};
      "proj:devRegistryDelete" = (task "${compose} down --volumes") // {wantedBy = [];};
      "proj:devClean" =
        (cleanTask false)
        // {
          wantedBy = [];
          showOutput = true;
        };
      "proj:devCleanApply" =
        (cleanTask true)
        // {
          wantedBy = [];
          showOutput = true;
        };
      "proj:check" = task ''
        test -z "$(gofmt -l cmd internal integration deploy/deployment_test.go sql/embed.go)"
        go vet ./...
        CGO_ENABLED=1 go test -race ./...
      '';
      "proj:vet" = (task "go vet ./...") // {wantedBy = [];};
      "proj:generate" = task "go generate ./internal/api";
      "proj:devTest" = (task "CGO_ENABLED=1 go test -count=1 -race -tags integration,browserintegration ./... -timeout 15m") // {wantedBy = [];};
      "proj:devTestFailFast" = (task "CGO_ENABLED=1 go test -count=1 -race -tags integration,browserintegration ./... -timeout 15m -failfast") // {wantedBy = [];};
      "proj:ci" =
        (task "CGO_ENABLED=1 go test -count=1 -race -tags integration,browserintegration ./... -timeout 15m")
        // {
          after = ["proj:devUp" "proj:vet"];
          wantedBy = [];
        };
    };
  cachix.enable = true;
  treefmt = {
    enable = true;
    config = {
      programs = {
        alejandra.enable = true;
        gofmt.enable = true;
        sqlfluff.enable = true;
        yamlfmt.enable = true;
      };
      settings.global.excludes = ["build/**" ".devenv/**" "**/*.gen.go" "deploy/charts/**/templates/**" "deploy/charts/**/files/**"];
    };
  };
  git-hooks.hooks = {
    treefmt.enable = true;
    shellcheck = {
      enable = true;
      args = ["-x"];
    };
  };
}
