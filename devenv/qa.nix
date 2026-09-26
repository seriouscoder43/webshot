{pkgs, ...}: {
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
      settings.global.excludes = ["build/**" ".devenv/**" "**/*.gen.go"];
    };
  };
  git-hooks.hooks = {
    treefmt.enable = true;
    shellcheck = {
      enable = true;
      args = ["-x"];
    };
    unicode_hygiene = {
      enable = true;
      entry = "python3 check_unicode_hygiene.py";
      package = pkgs.python3;
      language = "system";
      files = "";
    };
  };
}
