{
  description = "Cloud-only Pulse GCE provider and preparation tools";
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/39ad350a0602fa0a58a544344e3e9187526ea45c";
  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" ];
      packagesFor = system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          version = "0.1.0";
          binaries = pkgs.buildGo126Module {
            pname = "pulse-gce-binaries";
            inherit version;
            src = pkgs.lib.cleanSource self;
            vendorHash = "sha256-zCpUpjeKMksLWdeDZZZ4VyTUS6l6BR25IDOGZvaueQQ=";
            subPackages = [ "cmd/pulse-gce" ];
            env.CGO_ENABLED = 0;
            preBuild = ''
              export XDG_CONFIG_HOME="$TMPDIR/config"
            '';
            ldflags = [ "-X github.com/colony-2/pulse-gce/cli.Version=${version}" ];
            doCheck = false;
            postInstall = ''
              dir="$out/libexec/pulse-gce"
              mkdir -p "$dir"
              for architecture in arm64 amd64; do
                GOOS=linux GOARCH="$architecture" GOTOOLCHAIN=local go build -mod=vendor -trimpath -buildvcs=false \
                  -o "$dir/pulse-gce-guest-$architecture" ./cmd/pulse-gce-guest
              done
            '';
          };
          pulse-gce = pkgs.runCommand "pulse-gce-${version}" { inherit version; pname = "pulse-gce"; } ''
            dir="$out/libexec/pulse-gce"
            mkdir -p "$out/bin" "$dir/tools" "$out/share/doc/pulse-gce"
            install -m 0755 ${binaries}/bin/pulse-gce "$out/bin/pulse-gce"
            for architecture in arm64 amd64; do
              ln -s ${binaries}/libexec/pulse-gce/pulse-gce-guest-"$architecture" "$dir/pulse-gce-guest-$architecture"
            done
            ln -s ${pkgs.go_1_26}/bin/go "$dir/tools/go"
            ln -s ${pkgs.git}/bin/git "$dir/tools/git"
            cp ${self}/docs/operator-setup.md "$out/share/doc/pulse-gce/"
          '';
        in { inherit pulse-gce; default = pulse-gce; };
    in { packages = builtins.listToAttrs (map (system: { name = system; value = packagesFor system; }) systems); };
}
