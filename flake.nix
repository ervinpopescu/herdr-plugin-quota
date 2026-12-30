{
  description = "Live AI coding agent quota popup, docked split, and tiered alerts for Herdr";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/23bf3288d87fd6d46b0f2ef6e7050b770839f5d6";
  };

  outputs =
    { nixpkgs, ... }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-darwin"
      ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
      manifest = builtins.fromTOML (builtins.readFile ./herdr-plugin.toml);

      mkPlugin =
        pkgs:
        let
          inherit (pkgs) lib;
          src = lib.fileset.toSource {
            root = ./.;
            fileset = lib.fileset.unions [
              ./go.mod
              ./go.sum
              ./herdr-plugin.toml
              ./cmd
              ./internal
              ./scripts/build.sh
            ];
          };

          # quota-axi (not in nixpkgs) and the optional npx fallback stay on the
          # user's PATH or quota_axi_cmd to keep the closure small and offline.
          package = pkgs.buildGoModule {
            pname = manifest.id;
            version = manifest.version;
            inherit src;

            vendorHash = "sha256-R+1WP/Zif9wjye8lV2YWDQKwleZl1SCy/cJIAFZl1W8=";
            subPackages = [ "cmd/herdr-plugin-quota" ];
            ldflags = [
              "-s"
              "-w"
            ];
            env.CGO_ENABLED = 0;

            # Tests run in checks.tests so nix flake check reports them separately.
            doCheck = false;

            postInstall = ''
              # Omit [[build]] from the packaged manifest; the binary is already built
              # and scripts/build.sh expects host sh and dirname.
              awk '
                /^\[\[build\]\]$/ { skip = 1; next }
                skip && /^\[/ { skip = 0 }
                !skip { print }
              ' herdr-plugin.toml > "$out/herdr-plugin.toml"
              chmod 644 "$out/herdr-plugin.toml"
            '';

            doInstallCheck = true;
            installCheckPhase = ''
              runHook preInstallCheck
              test -x "$out/bin/herdr-plugin-quota"
              test -f "$out/herdr-plugin.toml"
              if test -e "$out/scripts"; then exit 1; fi
              if grep -q '^\[\[build\]\]' "$out/herdr-plugin.toml"; then exit 1; fi
              grep -q '^\[\[startup\]\]' "$out/herdr-plugin.toml"

              set +e
              usage=$(env -i "$out/bin/herdr-plugin-quota" 2>&1)
              rc=$?
              set -e
              test "$rc" -eq 2
              printf '%s\n' "$usage" | grep -q "usage: herdr-plugin-quota"

              checkDir=$(mktemp -d)
              mkdir -p "$checkDir/home" "$checkDir/cfg" "$checkDir/state" "$checkDir/bin"
              printf '#!%s\n' "${pkgs.stdenv.shell}" > "$checkDir/bin/fixture-quota"
              cat >> "$checkDir/bin/fixture-quota" <<'EOF'
              printf '%s\n' '{"generatedAt":"2026-01-01T00:00:00Z","schemaVersion":5,"providers":[{"provider":"fixture","plan":"test","windows":[{"id":"five_hour","label":"session","kind":"session","percentRemaining":47,"resetsAt":"2026-01-01T05:00:00Z"}],"state":{"status":"fresh","stale":false,"refreshedAt":"2026-01-01T00:00:00Z"},"quotaSemantics":{"status":"known","effectiveAvailability":[{"scope":"all_models","status":"known","effectivePercentRemaining":47,"boundedBy":["five_hour"],"limitingWindowIds":["five_hour"]}]}}]}'
              EOF
              chmod +x "$checkDir/bin/fixture-quota"

              # Empty PATH without quota_axi_cmd fails clearly without writing an empty snapshot.
              set +e
              setupErr=$(env -i HOME="$checkDir/home" HERDR_PLUGIN_CONFIG_DIR="$checkDir/cfg" HERDR_PLUGIN_STATE_DIR="$checkDir/state" PATH="" "$out/bin/herdr-plugin-quota" setup 2>&1 >/dev/null)
              setupRc=$?
              refreshErr=$(env -i HOME="$checkDir/home" HERDR_PLUGIN_CONFIG_DIR="$checkDir/cfg" HERDR_PLUGIN_STATE_DIR="$checkDir/state" PATH="" "$out/bin/herdr-plugin-quota" refresh 2>&1 >/dev/null)
              refreshRc=$?
              set -e
              test "$setupRc" -ne 0
              test -f "$checkDir/cfg/config.toml"
              printf '%s\n' "$setupErr" | grep -q "quota-axi"
              test "$refreshRc" -ne 0
              printf '%s\n' "$refreshErr" | grep -q "quota-axi"
              if test -e "$checkDir/state/snapshot.json"; then exit 1; fi

              # Empty PATH with a fixture quota_axi_cmd reads quota without live credentials.
              printf 'quota_axi_cmd = "%s"\n' "$checkDir/bin/fixture-quota" > "$checkDir/cfg/config.toml"
              env -i HOME="$checkDir/home" HERDR_PLUGIN_CONFIG_DIR="$checkDir/cfg" HERDR_PLUGIN_STATE_DIR="$checkDir/state" PATH="" "$out/bin/herdr-plugin-quota" refresh
              grep -q '"provider": "fixture"' "$checkDir/state/snapshot.json"
              grep -q '"plan": "test"' "$checkDir/state/snapshot.json"
              grep -q '"effective_percent_remaining": 47' "$checkDir/state/snapshot.json"

              # A subsequent failed refresh keeps the last good reading, marks it stale, and records last_error.
              printf 'quota_axi_cmd = ""\n' > "$checkDir/cfg/config.toml"
              set +e
              env -i HOME="$checkDir/home" HERDR_PLUGIN_CONFIG_DIR="$checkDir/cfg" HERDR_PLUGIN_STATE_DIR="$checkDir/state" PATH="" "$out/bin/herdr-plugin-quota" refresh >/dev/null 2>&1
              failRc=$?
              set -e
              test "$failRc" -ne 0
              grep -q '"provider": "fixture"' "$checkDir/state/snapshot.json"
              grep -q '"effective_percent_remaining": 47' "$checkDir/state/snapshot.json"
              grep -q '"stale": true' "$checkDir/state/snapshot.json"
              grep -q '"last_error":.*quota-axi' "$checkDir/state/snapshot.json"
              runHook postInstallCheck
            '';

            meta = {
              description = manifest.description;
              homepage = "https://github.com/ervinpopescu/herdr-plugin-quota";
              mainProgram = "herdr-plugin-quota";
              platforms = systems;
            };
          };

          mkGoCheck =
            drvName: extraInputs: command:
            pkgs.runCommand drvName
              {
                nativeBuildInputs = [ pkgs.go ] ++ extraInputs;
              }
              ''
                cp -r ${src} src
                chmod -R u+w src
                cd src
                ln -s ${package.goModules} vendor
                export HOME="$TMPDIR"
                export GOCACHE="$TMPDIR/go-cache"
                export GOPATH="$TMPDIR/go"
                export GOPROXY=off
                export GOSUMDB=off
                export GOTOOLCHAIN=local
                export CGO_ENABLED=0
                ${command}
                touch "$out"
              '';
        in
        {
          inherit package mkGoCheck;
        };
    in
    {
      packages = forAllSystems (
        pkgs:
        let
          built = mkPlugin pkgs;
        in
        {
          herdr-plugin-quota = built.package;
          default = built.package;
        }
      );

      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          packages = [
            pkgs.go
            pkgs.nixfmt
            pkgs.shellcheck
          ];
        };
      });

      formatter = forAllSystems (pkgs: pkgs.nixfmt);

      checks = forAllSystems (
        pkgs:
        let
          built = mkPlugin pkgs;
          nixSrc = pkgs.lib.fileset.toSource {
            root = ./.;
            fileset = pkgs.lib.fileset.fileFilter (file: file.hasExt "nix") ./.;
          };
        in
        {
          build = built.package;

          # Short derivation name keeps TMPDIR socket paths under macOS's 104-byte sun_path limit.
          tests = built.mkGoCheck "hq-t" [ ] ''
            go test -mod=vendor -count=1 ./...
          '';

          lint = built.mkGoCheck "herdr-plugin-quota-lint" [ pkgs.shellcheck ] ''
            go vet -mod=vendor ./...
            # SC1007 flags the existing POSIX "CDPATH= cd" idiom in scripts/build.sh.
            shellcheck -e SC1007 scripts/build.sh
          '';

          nixfmt =
            pkgs.runCommand "herdr-plugin-quota-nixfmt"
              {
                nativeBuildInputs = [ pkgs.nixfmt ];
              }
              ''
                find ${nixSrc} -type f -name '*.nix' -exec nixfmt --check {} +
                touch "$out"
              '';
        }
      );
    };
}
