def missing: (.licenses // []) | . == [] or any(.[]; .expression // .license.id | . == null);
def id: "\(.name)@\(.version)";
def plain: ascii_downcase | gsub("[-_.]+"; "-");
($ARGS.named.locked // []) as $locked
| [.components[]? | id | plain] as $here
| (($recorded | keys) - [.components[]? | select(missing) | id]
    | map(select(plain as $key | ($locked | map(plain) | index([$key]) != null) and ($here | index([$key]) == null) | not))) as $stale
| if $stale != [] then
    "licenses that are recorded and not needed: \($stale | join(", "))\n" | halt_error(1)
  else
    (.components[]? | select(missing and $recorded[id] != null)) |= (.licenses = [{expression: $recorded[id]}])
  end
