{
  outputs = {self}:
    (import ./flake_shim.nix).outputs {
      lockFile = ./devenv.lock;
      root = self.outPath;
    };
}
