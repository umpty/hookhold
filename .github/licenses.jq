[
  "0BSD", "Apache-2.0", "Apache-2.0 WITH LLVM-exception", "Apache-2.0 WITH Swift-exception",
  "BSD-2-Clause", "BSD-3-Clause",
  "BSL-1.0", "BlueOak-1.0.0", "blessing", "CC-BY-4.0", "CC0-1.0", "CDLA-Permissive-2.0", "ISC", "MIT",
  "MIT-0", "MPL-2.0", "OFL-1.1", "PSF-2.0", "Unicode-3.0", "Zlib"
] as $allowed
| def plain:
    split(" OR ")
    | any(split(" AND ") | all(. as $license | $license == "#" or ($allowed | index([$license]) != null)));
  def permitted:
    if test("\\([^()]*\\)") then
      capture("^(?<before>.*)\\((?<inner>[^()]*)\\)(?<after>.*)$")
      | .before + (if .inner | plain then "#" else "?" end) + .after
      | permitted
    else plain end;
[
  (.components // []) | .. | objects | select(has("purl"))
  | ([.licenses[]? | .expression // .license.id // .license.name // "unknown"]) as $licenses
  | select(($licenses | length) == 0 or ($licenses | all(gsub("#"; "?") | permitted) | not))
  | "\(.name) \(.version): \(if $licenses == [] then "no license" else $licenses | join(", ") end)"
]
| unique
| if length > 0 then "licenses not on the allow list:\n\(join("\n"))\n" | halt_error(1) else empty end
