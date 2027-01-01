{
  pkgs,
  inputs,
  config,
  ...
}: let
  lib = pkgs.lib;
  # Images and the dev guest are Linux on every host. On a Mac, Nix builds them
  # through an aarch64-linux builder.
  linuxPkgs =
    if pkgs.stdenv.hostPlatform.isLinux
    then pkgs
    else if pkgs.stdenv.hostPlatform.isDarwin && pkgs.stdenv.hostPlatform.isAarch64
    then import pkgs.path {system = "aarch64-linux";}
    else throw "dev hosts are Linux amd64/arm64 or macOS arm64";
  # Go settings shared by the shell, its tasks and every Go build in the sandbox.
  # Cache and module directories stay per context: build/.go in the shell and the
  # build's own temporary directory in the sandbox.
  goSettings = {
    CGO_ENABLED = "0";
    GOTOOLCHAIN = "local";
  };
  # The shell runs pgmigrate on the host; the migrate image runs the Linux build.
  pgmigrateFor = pkgs: let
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
  pgmigrate = pgmigrateFor pkgs;
  linuxPgmigrate = pgmigrateFor linuxPkgs;
  fontconfig = linuxPkgs.makeFontsConf {fontDirectories = [linuxPkgs.dejavu_fonts linuxPkgs.liberation_ttf];};
  webLock = lib.importJSON ./nondevenv.lock;
  webSources =
    lib.mapAttrs (name: source:
      if source ? narHash
      then builtins.fetchTree source
      else throw "Missing narHash for ${name} in nondevenv.lock")
    webLock.sources;
  # ReplayWeb.page ships wabac's service worker alongside its UI.
  replayWorker = linuxPkgs.stdenvNoCC.mkDerivation (finalAttrs: {
    pname = "webshot-replay-worker";
    version = (lib.importJSON "${webSources.wabacSrc}/package.json").version;
    src = webSources.wabacSrc;
    missingHashes = (linuxPkgs.formats.json {}).generate "wabac-yarn-hashes.json" webLock.yarn.missingHashes;
    offlineCache = linuxPkgs.yarn-berry_4.fetchYarnBerryDeps {
      inherit (finalAttrs) src missingHashes;
      hash = webLock.yarn.cacheHash;
    };
    nativeBuildInputs = with linuxPkgs; [nodejs yarn-berry_4 yarn-berry_4.yarnBerryConfigHook];
    # Wombat is part of the patch and is available after Yarn installs it.
    buildPhase = ''
      runHook preBuild
      patch --batch --forward --fuzz=0 -p1 < ${./patches/replaywebpage-use-archived-responsive-images.patch}
      yarn build
      runHook postBuild
    '';
    doCheck = true;
    checkPhase = ''
      node --test test/archived-images.test.js
    '';
    installPhase = ''
      install -Dm644 dist/sw.js $out/sw.js
    '';
  });
  assets = linuxPkgs.runCommand "webshot-assets" {} ''
    mkdir -p $out/web_ui/vendor/replaywebpage $out/rapidoc $out/sql
    cp -r ${./web_ui}/. $out/web_ui/
    cp -r ${./schema} $out/schema
    cp -r ${./sql/schema} $out/sql/schema
    cp ${webSources.htmxSrc}/dist/htmx.min.js $out/web_ui/vendor/
    cp ${webSources.htmxJsonEncSrc}/dist/json-enc.min.js $out/web_ui/vendor/
    cp ${webSources.htmxClientSideTemplatesSrc}/dist/client-side-templates.min.js $out/web_ui/vendor/
    cp ${webSources.htmxResponseTargetsSrc}/dist/response-targets.min.js $out/web_ui/vendor/
    cp ${webSources.nunjucksSrc}/browser/nunjucks.min.js $out/web_ui/vendor/
    cp ${webSources.replaywebpageSrc}/ui.js ${replayWorker}/sw.js $out/web_ui/vendor/replaywebpage/
    cp ${webSources.rapidocSrc}/dist/rapidoc-min.js $out/rapidoc/
  '';
  webshot = linuxPkgs.buildGo127Module {
    pname = "webshot";
    version = "0.1.0";
    src = lib.cleanSourceWith {
      src = ./.;
      filter = path: type: let
        rel = lib.removePrefix (toString ./. + "/") (toString path);
        top = builtins.head (lib.splitString "/" rel);
      in
        builtins.elem top ["cmd" "internal" "go.mod" "go.sum" "sql"]
        || builtins.elem rel ["deploy" "deploy/values" "deploy/values/yandex.example.yaml"];
    };
    vendorHash = "sha256-3GbC1wSP0PE9a5ra6QB/46f4Qm8XJdMMClNXJhwkLHE=";
    subPackages = [
      "cmd/webshotd"
      "cmd/captured"
      "cmd/egressd"
      "cmd/replayprobe"
      "cmd/verify-isolation"
      "cmd/prepare-node"
      "cmd/s3-credential-writer"
      "cmd/s3-credential-fixture"
    ];
    env = goSettings;
    tags = ["netgo" "osusergo"];
    ldflags = ["-s" "-w"];
    passthru = {pgmigrate = linuxPgmigrate;};
    nativeBuildInputs = [linuxPkgs.binutils];
    postInstall = ''
      go run ./cmd/proj static-binaries "$out/bin"
      mkdir -p $out/share/webshot
      ln -s ${assets} $out/share/webshot/assets
    '';
    meta = {
      platforms = ["x86_64-linux" "aarch64-linux"];
      mainProgram = "webshotd";
    };
  };
  # Sent over SSH for each benchmark. Keep it out of the VM generation so
  # changing the sampler never requires restarting the running guest.
  benchmarkSampler = linuxPkgs.buildGo127Module {
    pname = "webshot-benchmark-sampler";
    version = "0.1.0";
    src = lib.fileset.toSource {
      root = ./.;
      fileset = lib.fileset.unions [./go.mod ./go.sum ./cmd/benchmark-sampler ./internal/benchmark/sampler];
    };
    vendorHash = null;
    proxyVendor = true;
    subPackages = ["cmd/benchmark-sampler"];
    env = goSettings;
  };
  imageSpecs = let
    # The native Go toolchain targets the 32-bit compatibility ABI directly; a
    # cross toolchain for that target is not cached and is built from source.
    compatTarget =
      if linuxPkgs.stdenv.hostPlatform.isx86_64
      then {GOARCH = "386";}
      else {
        GOARCH = "arm";
        GOARM = "7";
      };
    compatProbe =
      linuxPkgs.runCommand "capture-abi-probe" {
        nativeBuildInputs = [linuxPkgs.go_1_27];
        env = goSettings // compatTarget // {GOOS = "linux";};
      } ''
        export GOCACHE="$TMPDIR/cache"
        mkdir -p $out/bin
        cd ${./cmd/capture-abi-probe}
        go build -trimpath -ldflags="-s -w" -o $out/bin/capture-abi-probe .
      '';
    x32Probe = linuxPkgs.runCommand "capture-x32-probe" {nativeBuildInputs = [linuxPkgs.binutils];} ''
      mkdir -p $out/bin
      as ${./deploy/security/probe-x32-amd64.S} -o probe.o
      ld -o $out/bin/capture-x32-probe probe.o
    '';
    binary = name:
      linuxPkgs.runCommand "${name}-root" {} ''
        mkdir -p $out/bin
        cp ${webshot}/bin/${name} $out/bin/${name}
      '';
    # The archive does not reference the store paths it contains, so the
    # vulnerability scan uses a file that references the scanned contents and
    # the config. Our static binaries have no runtime dependencies and
    # govulncheck covers them, so the scan never waits for a Go build.
    layered = scanned: args: {
      inherit scanned;
      image = linuxPkgs.dockerTools.buildLayeredImage args;
      contents = linuxPkgs.writeText "${baseNameOf args.name}-contents.json" (builtins.toJSON {
        contents = scanned;
        inherit (args) config;
      });
    };
    image = name: extra: static:
      layered ([linuxPkgs.cacert] ++ extra) {
        name = "webshot/${name}";
        tag = "local";
        contents = [(binary name) linuxPkgs.cacert] ++ extra ++ static;
        config = {
          Entrypoint = ["/bin/${name}"];
          User = "1000:1000";
          WorkingDir = "/work";
          Env = ["PATH=/bin" "HOME=/work" "FONTCONFIG_FILE=${fontconfig}"];
        };
      };
    chromium = let
      browser = linuxPkgs.ungoogled-chromium.browser.out;
    in
      linuxPkgs.buildEnv {
        name = "capture-browser-root";
        paths = [browser linuxPkgs.nss.tools];
        pathsToLink = ["/bin"];
        # The capture and replay commands supply the headless launch flags.
        postBuild = ''
          ln -s "${browser}/libexec/chromium/chromium" "$out/bin/chromium"
        '';
      };
    fonts = linuxPkgs.runCommand "capture-fonts" {} ''
      mkdir -p $out/etc/fonts
      ln -s ${fontconfig} $out/etc/fonts/fonts.conf
    '';
    imageAssets = linuxPkgs.runCommand "webshot-assets-root" {} ''
      mkdir -p $out/share
      ln -s ${assets} $out/share/webshot
    '';
    passwd = linuxPkgs.runCommand "webshot-passwd" {} ''
      mkdir -p $out/etc
      echo 'webshot:x:1000:1000:Webshot:/work:/bin/false' > $out/etc/passwd
      echo 'webshot:x:1000:' > $out/etc/group
    '';
    infra = name: contents: entrypoint: let
      all = contents ++ [passwd linuxPkgs.cacert linuxPkgs.dockerTools.binSh];
    in
      layered all {
        name = "webshot/${name}";
        tag = "local";
        contents = all;
        config = {
          Entrypoint = entrypoint;
          User = "1000:1000";
          Env = ["PATH=${linuxPkgs.lib.makeBinPath (contents ++ [linuxPkgs.coreutils])}" "HOME=/work"];
        };
      };
    postgresStart = linuxPkgs.writeShellScript "postgres-start" ''
      set -euo pipefail
      if [ ! -f /data/pg/PG_VERSION ]; then
        ${linuxPkgs.postgresql_18}/bin/initdb -D /data/pg --username=postgres --auth=trust --encoding=UTF8 --locale=C
        printf 'host all all all trust\n' >> /data/pg/pg_hba.conf
      fi
      exec ${linuxPkgs.postgresql_18}/bin/postgres -D /data/pg -h 0.0.0.0 -k /tmp
    '';
  in {
    prepareImage = image "prepare-node" [] [];
    verifyImage = image "verify-isolation" [] [];
    webshotdImage = image "webshotd" [imageAssets] [];
    capturedImage = image "captured" [chromium fonts] ([compatProbe] ++ lib.optionals linuxPkgs.stdenv.hostPlatform.isx86_64 [x32Probe]);
    replayprobeImage = image "replayprobe" [chromium fonts] [];
    egressdImage = image "egressd" [] [];
    postgresImage = infra "postgres" [linuxPkgs.postgresql_18] [postgresStart];
    seaweedfsImage = infra "seaweedfs" [linuxPkgs.seaweedfs] ["${linuxPkgs.seaweedfs}/bin/weed"];
    fixturesImage = infra "fixtures" [linuxPkgs.nginx imageAssets] ["${linuxPkgs.nginx}/bin/nginx" "-c" "/fixtures/nginx.conf" "-g" "daemon off; pid /tmp/nginx.pid;"];
    migrateImage = infra "migrate" [linuxPgmigrate linuxPkgs.postgresql_18 linuxPkgs.python3 imageAssets] ["${linuxPkgs.python3}/bin/python3" "/initialization/migrate.py"];
    s3CredentialWriterImage = image "s3-credential-writer" [] [];
    s3CredentialFixtureImage = image "s3-credential-fixture" [] [];
  };
  images = lib.mapAttrs (name: spec: spec.image) imageSpecs;
  imageContents = linuxPkgs.linkFarm "webshot-image-contents" (lib.mapAttrs (name: spec: spec.contents) imageSpecs);
  # nixpkgs CPE identifiers of the derivations reachable from the scanned image
  # contents through derivation attributes, keyed by derivation path for
  # proj:vulncheck. Runtime dependencies referenced only from strings are not
  # reachable; the scan matches those by name.
  imageIdentifiers = let
    entry = drv: {
      key = builtins.unsafeDiscardStringContext drv.drvPath;
      inherit drv;
    };
    derivations = values:
      lib.filter (value: let
        checked = builtins.tryEval (lib.isDerivation value && builtins.isString value.drvPath);
      in
        checked.success && checked.value)
      (lib.flatten values);
    # buildEnv passes its paths inside attribute sets, and wrappers name what
    # they wrap in passthru attributes.
    inputs = drv: let
      nested = value:
        if builtins.isAttrs value && !lib.isDerivation value
        then lib.attrValues value
        else value;
      values =
        builtins.tryEval (map nested (lib.flatten (lib.attrValues (drv.drvAttrs or {})))
          ++ map (name: drv.${name} or []) ["browser" "unwrapped"]);
    in
      if values.success
      then derivations values.value
      else [];
    reachable = builtins.genericClosure {
      startSet = map entry (derivations (lib.concatMap (spec: spec.scanned) (lib.attrValues imageSpecs)));
      operator = item: map entry (inputs item.drv);
    };
    identify = item: let
      ids = item.drv.meta.identifiers or {};
      parts = (lib.head ((ids.possibleCPEs or []) ++ [{cpeParts = ids.cpeParts or {};}])).cpeParts;
      fields = {
        vendor = parts.vendor or null;
        product = parts.product or null;
        version = parts.version or null;
        update = parts.update or null;
      };
    in
      {drvPath = item.key;} // lib.filterAttrs (name: value: value != null) fields;
  in
    map identify reachable;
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
    "s3-credential-writer" = images.s3CredentialWriterImage;
    "s3-credential-fixture" = images.s3CredentialFixtureImage;
  };
  imageBundle = linuxPkgs.linkFarm "webshot-images" (
    lib.mapAttrsToList (name: path: {
      name = name + ".tar.gz";
      inherit path;
    })
    namedImages
    ++ [
      {
        name = "paths.json";
        path = linuxPkgs.writeText "image-paths.json" (builtins.toJSON (lib.mapAttrs' (name: path: lib.nameValuePair ("outputs.images." + name) (toString path)) images));
      }
    ]
    ++ [
      {
        name = "sources.json";
        path = linuxPkgs.writeText "image-sources.json" (builtins.toJSON (lib.mapAttrs (name: image: {
            archive = toString image;
            tag = builtins.substring 11 32 (toString image);
          })
          namedImages));
      }
    ]
  );
  task = exec: {
    cwd = config.devenv.root;
    inherit exec;
  };
  proj = "go run ./cmd/proj";
  sqlc = "go run ./internal/store/generator ${lib.getExe pkgs.sqlc}";
  # The same plugin runs in the NixOS guest and kind's node image.
  cniTuning = linuxPkgs.cni-plugins.overrideAttrs (prev: {
    env = prev.env // {inherit (goSettings) CGO_ENABLED;};
    subPackages = ["plugins/meta/tuning"];
  });
  # The guest is Linux; its QEMU runner is built for the host.
  devVM =
    (linuxPkgs.nixos [
      ./deploy/cluster/vm.nix
      {
        virtualisation.host.pkgs = pkgs;
        _module.args = {inherit cniTuning;};
      }
    ]).vm;
  policyArg = "--policy ${pkgs.skopeo}/etc/containers/default-policy.json";
  buildTask = task "${proj} build";
  vulncheckTask = mode:
    (task "${proj} vulncheck --mode ${mode}")
    // {
      after = ["proj:goDirs"];
      wantedBy = [];
      showOutput = true;
    };
  publishTasks = mode:
    lib.mapAttrs' (name: image:
      lib.nameValuePair "proj:${mode}Publish-${name}" ((task "${proj} publish --image ${name} ${policyArg}")
        // {
          after = ["proj:${mode}Build" "proj:${mode}Registry"];
          wantedBy = [];
        }))
    namedImages;
  modeTasks = mode: {
    "proj:${mode}Build" = buildTask;
    "proj:${mode}Status" =
      (task "helmfile -e ${mode} status")
      // {
        showOutput = true;
        wantedBy = [];
      };
    "proj:${mode}Logs" =
      (task "${proj} logs --mode ${mode}")
      // {
        showOutput = true;
        wantedBy = [];
      };
    "proj:${mode}DbMigrate" = (task "helmfile -e ${mode} -l name=initialization sync --include-needs") // {wantedBy = [];};
  };
  stackTasks = mode: {
    "proj:${mode}Cluster" =
      (task "${proj} cluster --mode ${mode}")
      // {
        after = [
          "proj:${
            if mode == "dev"
            then "devVM"
            else "ciDocker"
          }"
        ];
        wantedBy = [];
      };
    "proj:${mode}Registry" =
      (task "${proj} registry --mode ${mode}")
      // {
        after = ["proj:${mode}Cluster"];
        wantedBy = [];
      };
    "proj:${mode}Publish" =
      (task "${proj} image-values")
      // {
        after = builtins.attrNames (publishTasks mode);
        wantedBy = [];
      };
    "proj:${mode}Up" =
      (task "${proj} up --mode ${mode}")
      // {
        after = ["proj:${mode}Publish"];
        showOutput = mode == "dev";
        wantedBy = [];
      };
  };
  cleanTask = apply: task "${proj} clean ${policyArg}${lib.optionalString apply " --apply"}";
in {
  outputs = {
    inherit webshot images imageBundle imageContents imageIdentifiers devVM benchmarkSampler cniTuning;
    packaging = {
      inherit pgmigrate assets;
      # Use the updated host fetcher with the worker selected by ReplayWeb.page.
      wabacYarn = pkgs.linkFarm "wabac-yarn" {
        "yarn.lock" = "${webSources.wabacSrc}/yarn.lock";
        yarn-berry-fetcher = lib.getExe pkgs.yarn-berry_4.yarn-berry-fetcher;
      };
    };
  };
  packages = with pkgs;
    [
      go_1_27
      gopls
      govulncheck
      xz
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
      nss.tools
      kubectl
      kind
      kubernetes-helm
      helmfile
      openssl
      openssh
      socat
      jq
      bash
      coreutils
    ]
    ++ [pgmigrate];
  env =
    goSettings
    // {
      GOPATH = "${config.devenv.root}/build/.go";
      GOBIN = "${config.devenv.root}/build/.go/bin";
      GOMODCACHE = "${config.devenv.root}/build/.go/pkg/mod";
      GOCACHE = "${config.devenv.root}/build/.go/cache";
      GOTMPDIR = "${config.devenv.root}/build/.go/tmp";
      GOENV = "${config.devenv.root}/build/.go/env";
      # Go telemetry and gopls use the XDG directories, independently of GOPATH.
      XDG_CACHE_HOME = "${config.devenv.root}/build/cache";
      XDG_CONFIG_HOME = "${config.devenv.root}/build/config";
    };
  enterShell = ''
    # Nix clears TMPDIR on shell entry; set it after that cleanup.
    export TMPDIR="$GOTMPDIR"
    export PATH="$GOBIN:$PATH"
  '';
  tasks =
    modeTasks "dev"
    // modeTasks "ci"
    // modeTasks "prod"
    // publishTasks "dev"
    // publishTasks "ci"
    // stackTasks "dev"
    // stackTasks "ci"
    // {
      "proj:goDirs" =
        (task ''
          mkdir -p "$GOPATH" "$GOBIN" "$GOMODCACHE" "$GOCACHE" "$GOTMPDIR" "$XDG_CACHE_HOME" "$XDG_CONFIG_HOME"
        '')
        // {
          before = ["devenv:enterShell" "proj:ciBuild" "proj:ciDocker" "proj:generate" "proj:vet"];
          wantedBy = [];
        };
      "proj:ciDocker" = (task "${proj} ci-docker") // {wantedBy = [];};
      "proj:devVMBuild" = (task "${proj} vm-build") // {wantedBy = [];};
      "proj:devVM" =
        (task "${proj} vm start build/dev/vm/runner/bin/run-webshot-dev-vm")
        // {
          after = ["proj:devVMBuild"];
          wantedBy = [];
        };
      "proj:devVMStop" = (task "${proj} vm stop") // {wantedBy = [];};
      "proj:devVMDelete" = (task "${proj} vm delete") // {wantedBy = [];};
      "proj:prodUp" = (task "helmfile -e prod sync") // {wantedBy = [];};
      "proj:devForward" = (task "${proj} forward start") // {wantedBy = [];};
      "proj:devForwardStop" = (task "${proj} forward stop") // {wantedBy = [];};
      "proj:devDown" =
        (task "${proj} down")
        // {
          after = ["proj:devVM"];
          wantedBy = [];
        };
      "proj:prodDown" = task "echo 'Production teardown requires an explicit drained maintenance operation.' >&2\nexit 1";
      "proj:devRegistryDown" = (task "${proj} vm exec systemctl stop docker-registry.service") // {wantedBy = [];};
      "proj:devRegistryDelete" =
        (task "${proj} vm exec systemctl stop docker-registry.service && ${proj} vm exec find /var/lib/docker-registry -mindepth 1 -delete")
        // {wantedBy = [];};
      "proj:devCleanPreview" =
        (cleanTask false)
        // {
          wantedBy = [];
          showOutput = true;
        };
      "proj:devClean" =
        (cleanTask true)
        // {
          wantedBy = [];
          showOutput = true;
        };
      "proj:update" =
        (task "${proj} update")
        // {
          after = ["proj:goDirs"];
          wantedBy = [];
          showOutput = true;
        };
      "proj:check" = task "${proj} check";
      "proj:vet" = (task "go vet ./...") // {wantedBy = [];};
      "proj:vulncheck" = vulncheckTask "dev";
      "proj:ciVulncheck" = vulncheckTask "ci";
      "proj:generate" = task "go generate ./internal/api && ${sqlc} generate";
      "proj:sqlcDiff" =
        (task "${sqlc} diff")
        // {
          after = ["proj:goDirs"];
          before = ["proj:check" "proj:ci"];
          wantedBy = [];
        };
      "proj:devTest" = (task "${proj} test") // {wantedBy = [];};
      "proj:devBenchmark" =
        (task ''${proj} benchmark --input "$DEVENV_TASK_INPUT"'')
        // {
          after = ["proj:goDirs" "proj:devUp"];
          wantedBy = [];
          showOutput = true;
        };
      "proj:devTestFailFast" = (task "${proj} test --fail-fast") // {wantedBy = [];};
      "proj:ci" =
        (task "${proj} test --mode ci")
        // {
          after = ["proj:ciUp" "proj:vet" "proj:ciVulncheck"];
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
