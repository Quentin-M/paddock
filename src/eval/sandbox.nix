# The sandbox every eval trial and its graders run in: the toolchains the bank needs and nothing
# else. The agent reaches its gateway through paddock's grants; no other host, no workspace.
# input nixpkgs: github:NixOS/nixpkgs/619c39f6eac5d1ed6b8f073a9414baf7034b2356
{ pkgs, ... }:
{
  imports = [ ./.devenv/sandbox.nix ];

  packages = with pkgs; [
    coreutils findutils gnugrep gnused gawk diffutils which git ripgrep fd jq gnumake
    go zig_0_16 jdk21_headless python3 ghidra
  ];

  env.GOTOOLCHAIN = "local";

  sandbox = {
    enforce = true;
    isolation.keychain = true;
  };
}
