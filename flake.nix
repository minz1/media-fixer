{
  description = "mendarr — self-healing media stack manager";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-parts.url = "github:hercules-ci/flake-parts";
  };

  outputs =
    inputs@{ flake-parts, ... }:
    flake-parts.lib.mkFlake { inherit inputs; } {
      systems = [
        "x86_64-linux"
        "aarch64-linux"
      ];

      perSystem =
        {
          pkgs,
          ...
        }:
        let
          commonArgs = {
            version = "0.1.0";
            src = ./.;
            vendorHash = "sha256-9ZYqRj0H+teq4fj3GCn6M8DuNBX45fd8v8QsyQeO7FY=";
            env.CGO_ENABLED = "0";
            ldflags = [
              "-s"
              "-w"
            ];
          };

          mendarr = pkgs.buildGo127Module (
            commonArgs
            // {
              pname = "mendarr";
              subPackages = [
                "."
                "cmd/mendarr-check"
              ];
              meta = {
                description = "Self-healing media stack manager";
                mainProgram = "mendarr";
              };
            }
          );

          mendarr-agent = pkgs.buildGo127Module (
            commonArgs
            // {
              pname = "mendarr-agent";
              subPackages = [ "cmd/mendarr-agent" ];
              meta = {
                description = "mendarr-agent sidecar for minz-media-0";
                mainProgram = "mendarr-agent";
              };
            }
          );

          mendarr-check = pkgs.buildGo127Module (
            commonArgs
            // {
              pname = "mendarr-check";
              subPackages = [ "cmd/mendarr-check" ];
              meta = {
                description = "Live tool-availability check for mendarr's agent tools";
                mainProgram = "mendarr-check";
              };
            }
          );
        in
        {
          packages = {
            default = mendarr;
            inherit mendarr mendarr-agent mendarr-check;
          };

          devShells.default = pkgs.mkShell {
            buildInputs = with pkgs; [
              go_1_27
              gopls
              gotools
              go-tools
              golangci-lint
            ];
          };

          devShells.e2e = pkgs.mkShell {
            packages = [
              (pkgs.python3.withPackages (p: [ p.playwright ]))
              pkgs.go_1_27
            ];
            PLAYWRIGHT_BROWSERS_PATH = "${pkgs.playwright-driver.browsers}";
            PLAYWRIGHT_SKIP_VALIDATE_HOST_REQUIREMENTS = "true";
          };
        };

      flake = {
        nixosModules.default = import ./nix/mendarr.nix;
        nixosModules.mendarr = import ./nix/mendarr.nix;
        nixosModules.mendarr-agent = import ./nix/mendarr-agent.nix;
      };
    };
}
