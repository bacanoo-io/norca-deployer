// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package programs

// posixFunctions are the commands on a Linux node. Between the test of a
// directory and its use nobody but root can change it: every directory on the
// way to it is root's own.
const posixFunctions = `# safe_dir stops when somebody else than root can change a directory.
safe_dir() {
  [ -d "$1" ] || die "$1 is no directory"
  owner=$(stat -c '%u %a' "$1")
  case $owner in
    '0 '*) ;;
    *) die "$1 belongs to the user ${owner%% *} and not to root, who could change the programs" ;;
  esac
  case ${owner#* } in
    *[2367] | *[2367]?) die "$1 has the mode ${owner#* }: others than root could change the programs" ;;
  esac
}
# real_dir prints a path without links, after a word. For the word checked
# every directory on the way is tested too.
real_dir() {
  rest=$2/ links=0 real=
  if [ "$1" = checked ]; then safe_dir /; fi
  while [ -n "$rest" ]; do
    name=${rest%%/*}
    rest=${rest#*/}
    case $name in
      '' | .) continue ;;
      ..)
        real=${real%/*}
        continue
        ;;
    esac
    if [ -L "$real/$name" ]; then
      links=$((links + 1))
      if [ "$links" -gt 40 ]; then die "$2 has too many links"; fi
      to=$(readlink "$real/$name")
      case $to in
        '' | *'
'*) die "the link $real/$name cannot be read" ;;
        /*) real= ;;
      esac
      rest=$to/$rest
      continue
    fi
    real=$real/$name
    if [ "$1" = checked ] && [ -e "$real" ]; then safe_dir "$real"; fi
  done
  printf '%s %s\n' "$1" "${real:-/}"
}
# dir_state knows a directory with its rights. Below a parent with setgid it
# has that bit too, which chmod of GNU keeps.
dir_state() {
  rights=
  if [ -d "$1" ]; then rights=$(stat -c '%u %g %a' "$1"); fi
  case $rights in
    '0 0 755' | '0 0 2755') echo 'dir ok' ;;
    *) echo 'dir other' ;;
  esac
}
# dir_names prints the names of what a directory has.
dir_names() {
  if [ ! -d "$1" ]; then return; fi
  echo 'dir there'
  for file in "$1"/* "$1"/.[!.]* "$1"/..?*; do
    if [ -e "$file" ] || [ -L "$file" ]; then printf 'name %s\n' "${file##*/}"; fi
  done
}
file_state() {
  if [ -L "$1/$2" ]; then
    echo 'file link - - -'
  elif [ -f "$1/$2" ]; then
    sum=$(sha256sum <"$1/$2")
    rights=other
    if [ "$(stat -c '%u %g %a' "$1/$2")" = '0 0 755' ]; then rights=ok; fi
    echo "file program ${sum%% *} $rights -"
  elif [ -e "$1/$2" ]; then
    echo 'file other - - -'
  else
    echo 'file none - - -'
  fi
}
# make_dir says when it made the directory. One that is there must be safe:
# mkdir without -p fails when it came in this moment.
make_dir() {
  umask 022
  mkdir -p "${1%/*}/"
  if [ -L "$1" ]; then die "$1 is a link"; fi
  if [ -e "$1" ]; then
    safe_dir "$1"
  else
    mkdir "$1"
    echo 'dir made'
  fi
  chown 0:0 "$1"
  chmod 0755 "$1"
}
# clean deletes what a broken upload left.
clean() {
  rm -f "$1/.$2.norca-new"*
}
place() {
  new=$1/.$2.norca-new
  chown 0:0 "$new"
  chmod 0755 "$new"
  sum=$(sha256sum <"$new")
  if [ "${sum%% *}" != "$3" ]; then
    rm -f "$new"
    die "$2 did not arrive whole: its digest is ${sum%% *} and not $3"
  fi
  mv -f "$new" "$1/$2"
  if command -v restorecon >/dev/null 2>&1; then restorecon "$1/$2" >/dev/null 2>&1 || :; fi
  log "program $1/$2 installed"
}
remove() {
  if [ -d "$1/$2" ] && [ ! -L "$1/$2" ]; then die "$1/$2 is a directory, which the deployer did not make"; fi
  if [ -e "$1/$2" ] || [ -L "$1/$2" ]; then log "program $1/$2 deleted"; fi
  rm -f "$1/$2" "$1/.$2.norca-new"*
  echo 'remove done'
}
remove_dir() {
  if [ -d "$1" ]; then rmdir "$1" 2>/dev/null || :; fi
}
remove_record() {
  rm -f "$1"
}
`
