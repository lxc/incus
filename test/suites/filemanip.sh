file_check_pull_noderef() {
    incus file pull "$1" "filemanip$2" "${TEST_DIR}/tmpfile"
    [ -h "${TEST_DIR}/tmpfile" ]
    [ "$(readlink "${TEST_DIR}/tmpfile")" = "$3" ]
    rm "${TEST_DIR}/tmpfile"
}

file_check_push_noderef() {
    incus file push "$1" "${TEST_DIR}$2" filemanip/tmpfile
    incus exec filemanip -- [ -h /tmpfile ]
    [ "$(incus exec filemanip readlink /tmpfile)" = "${TEST_DIR}$3" ]
    incus file delete filemanip/tmpfile
    incus file push -a "${TEST_DIR}$2" filemanip/tmpfile
    incus file copy "$1" filemanip/tmpfile filemanip2/tmpfile2
    incus exec filemanip2 -- [ -h /tmpfile2 ]
    [ "$(incus exec filemanip2 readlink /tmpfile2)" = "${TEST_DIR}$3" ]
    incus file delete filemanip/tmpfile
    incus file delete filemanip2/tmpfile2
}

file_check_pull_deref() {
    incus file pull "$1" "filemanip$2" "${TEST_DIR}/tmpfile"
    [ ! -h "${TEST_DIR}/tmpfile" ]
    [ "$(cat "${TEST_DIR}/tmpfile")" = "$3" ]
    rm "${TEST_DIR}/tmpfile"
}

file_check_push_deref() {
    incus file push "$1" "${TEST_DIR}$2" filemanip/tmpfile
    incus exec filemanip -- [ ! -h /tmpfile ]
    [ "$(incus file pull filemanip/tmpfile -)" = "$3" ]
    incus file delete filemanip/tmpfile
    incus file push -a "${TEST_DIR}$2" filemanip/tmpfile
    incus file copy "$1" filemanip/tmpfile filemanip2/tmpfile2
    incus exec filemanip2 -- [ ! -h /tmpfile2 ]
    [ "$(incus file pull filemanip2/tmpfile2 -)" = "$3" ]
    incus file delete filemanip/tmpfile
    incus file delete filemanip2/tmpfile2
}

file_check_pull_noderef_dir() {
    incus file pull "$1" "filemanip$2" "${TEST_DIR}/tmpdir"
    [ -h "${TEST_DIR}/tmpdir/$3" ]
    [ "$(readlink "${TEST_DIR}/tmpdir/$3")" = "$4" ]
    rm -rf "${TEST_DIR}/tmpdir"
}

file_check_push_noderef_dir() {
    incus file push "$1" "${TEST_DIR}$2" filemanip/tmpdir
    incus exec filemanip -- [ -h "/tmpdir/$3" ]
    [ "$(incus exec filemanip readlink "/tmpdir/$3")" = "${TEST_DIR}$4" ]
    incus file delete -f filemanip/tmpdir
    incus file push -a "${TEST_DIR}$2" filemanip/tmpdir
    incus file copy "$1" filemanip/tmpdir filemanip2/tmpdir2
    incus exec filemanip2 -- [ -h "/tmpdir2/$3" ]
    [ "$(incus exec filemanip2 readlink "/tmpdir2/$3")" = "${TEST_DIR}$4" ]
    incus file delete -f filemanip/tmpdir
    incus file delete -f filemanip2/tmpdir2
}

file_check_pull_deref_dir() {
    incus file pull "$1" "filemanip$2" "${TEST_DIR}/tmpdir"
    [ ! -h "${TEST_DIR}/tmpdir/$3" ]
    [ "$(cat "${TEST_DIR}/tmpdir/$3")" = "$4" ]
    rm -rf "${TEST_DIR}/tmpdir"
}

file_check_push_deref_dir() {
    incus file push "$1" "${TEST_DIR}$2" filemanip/tmpdir
    incus exec filemanip -- [ ! -h "/tmpdir/$3" ]
    [ "$(incus file pull "filemanip/tmpdir/$3" -)" = "$4" ]
    incus file delete -f filemanip/tmpdir
    incus file push -a "${TEST_DIR}$2" filemanip/tmpdir
    incus file copy "$1" filemanip/tmpdir filemanip2/tmpdir2
    incus exec filemanip2 -- [ ! -h "/tmpdir2/$3" ]
    [ "$(incus file pull "filemanip2/tmpdir2/$3" -)" = "$4" ]
    incus file delete -f filemanip/tmpdir
    incus file delete -f filemanip2/tmpdir2
}

test_filemanip() {
    # Workaround for shellcheck getting confused by "cd"
    set -e
    ensure_import_testimage
    ensure_has_localhost_remote "${INCUS_ADDR}"

    echo "test" > "${TEST_DIR}"/filemanip

    incus project create test -c features.profiles=false -c features.images=false -c features.storage.volumes=false
    incus project switch test
    incus launch testimage filemanip
    incus exec filemanip -- ln -s /tmp/ /tmp/outside
    incus file push "${TEST_DIR}"/filemanip filemanip/tmp/outside/

    [ ! -f /tmp/filemanip ]
    incus exec filemanip -- ls /tmp/filemanip

    # /proc must show the instance's namespaces, not the host's
    [ "$(incus file pull filemanip/proc/sys/kernel/hostname - --project=test)" = "filemanip" ]

    # missing files should return 404
    err=$(my_curl -o /dev/null -w "%{http_code}" -X GET "https://${INCUS_ADDR}/1.0/instances/filemanip/files?path=/tmp/foo")
    [ "${err}" -eq "404" ]

    # incus {push|pull} -r
    mkdir "${TEST_DIR}"/source
    mkdir "${TEST_DIR}"/source/another_level
    chown 1000:1000 "${TEST_DIR}"/source/another_level
    echo "foo" > "${TEST_DIR}"/source/foo
    echo "bar" > "${TEST_DIR}"/source/bar
    ln -s bar "${TEST_DIR}"/source/baz

    # Without --archive, ownership isn't preserved but permissions are.
    chmod 4750 "${TEST_DIR}"/source/foo
    incus file push -p -r "${TEST_DIR}"/source filemanip/tmp/ptest/source

    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source/another_level)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source/another_level)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source)" = "755" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source/foo)" = "750" ]
    [ "$(incus exec filemanip -- readlink /tmp/ptest/source/baz)" = "bar" ]

    incus exec filemanip -- rm -rf /tmp/ptest/source

    # With --archive, ownership, timestamps and special mode bits are preserved.
    touch -d @1000000000 "${TEST_DIR}"/source/foo
    incus file push -p -a "${TEST_DIR}"/source filemanip/tmp/ptest/source

    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source)" = "$(id -u)" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source)" = "$(id -g)" ]
    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source/another_level)" = "1000" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source/another_level)" = "1000" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source)" = "755" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source/foo)" = "4750" ]
    [ "$(incus exec filemanip -- stat -c "%Y" /tmp/ptest/source/foo)" = "1000000000" ]
    [ "$(incus exec filemanip -- readlink /tmp/ptest/source/baz)" = "bar" ]

    incus exec filemanip -- rm -rf /tmp/ptest/source
    chmod 644 "${TEST_DIR}"/source/foo

    # Test pushing/pulling a file with spaces
    echo "foo" > "${TEST_DIR}/source/file with spaces"

    incus file push -p -r "${TEST_DIR}"/source filemanip/tmp/ptest
    incus exec filemanip -- find /tmp/ptest/source | grep -q "file with spaces"
    rm -rf "${TEST_DIR}/source/file with spaces"

    incus file pull -p -r filemanip/tmp/ptest "${TEST_DIR}/dest"
    find "${TEST_DIR}/dest/" | grep "file with spaces"
    rm -rf "${TEST_DIR}/dest"

    # Check that file permissions are not applied to intermediate directories
    incus file push -p --mode=400 "${TEST_DIR}"/source/foo \
        filemanip/tmp/ptest/d1/d2/foo

    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/d1)" = "755" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/d1/d2)" = "755" ]

    incus exec filemanip -- rm -rf /tmp/ptest/d1

    # Special case where we are in the same directory as the one we are currently
    # created.
    oldcwd=$(pwd)
    cd "${TEST_DIR}"

    incus file push -r source filemanip/tmp/ptest

    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source)" = "755" ]

    incus exec filemanip -- rm -rf /tmp/ptest/source

    # Special case where we are overriding combinations of UID/GID and mode, for both recursive and
    # non-recursive operations. Without --archive, ownership defaults to the volume's writer (root).

    incus file push -r --uid=1234 --gid=5678 source filemanip/tmp/ptest
    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source)" = "1234" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source)" = "5678" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source)" = "755" ]
    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source/foo)" = "1234" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source/foo)" = "5678" ]
    # The mode is NOT applied recursively.
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source/foo)" = "644" ]
    incus exec filemanip -- rm -rf /tmp/ptest/source

    incus file push -r --mode=751 source filemanip/tmp/ptest
    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source)" = "751" ]
    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source/foo)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source/foo)" = "0" ]
    # The mode is NOT applied recursively.
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source/foo)" = "644" ]
    incus exec filemanip -- rm -rf /tmp/ptest/source

    incus file push -r --uid=1234 --gid=5678 --mode=751 source filemanip/tmp/ptest
    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source)" = "1234" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source)" = "5678" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source)" = "751" ]
    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source/foo)" = "1234" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source/foo)" = "5678" ]
    # The mode is NOT applied recursively.
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source/foo)" = "644" ]
    incus exec filemanip -- rm -rf /tmp/ptest/source

    incus file push -pr --uid=1234 --gid=5678 source/foo filemanip/tmp/ptest/source/
    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source)" = "1234" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source)" = "5678" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source)" = "755" ]
    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source/foo)" = "1234" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source/foo)" = "5678" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source/foo)" = "644" ]
    incus exec filemanip -- rm -rf /tmp/ptest/source

    incus file push -pr --mode=751 source/foo filemanip/tmp/ptest/source/
    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source)" = "755" ]
    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source/foo)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source/foo)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source/foo)" = "751" ]
    incus exec filemanip -- rm -rf /tmp/ptest/source

    incus file push -pr --uid=1234 --gid=5678 --mode=751 source/foo filemanip/tmp/ptest/source/
    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source)" = "1234" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source)" = "5678" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source)" = "755" ]
    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source/foo)" = "1234" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source/foo)" = "5678" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source/foo)" = "751" ]
    incus exec filemanip -- rm -rf /tmp/ptest/source

    # Special case where we are in the same directory as the one we are currently
    # created.
    cd source

    incus file push -a ./ filemanip/tmp/ptest

    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/another_level)" = "1000" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/another_level)" = "1000" ]

    incus exec filemanip -- rm -rf /tmp/ptest/*

    incus file push -r ../source filemanip/tmp/ptest

    [ "$(incus exec filemanip -- stat -c "%u" /tmp/ptest/source)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%g" /tmp/ptest/source)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%a" /tmp/ptest/source)" = "755" ]

    # Switch back to old working directory.
    cd "${oldcwd}"

    incus launch testimage filemanip2
    mkdir "${TEST_DIR}"/dest
    incus exec filemanip -- chown 1000:1000 /tmp/ptest/source/foo
    incus exec filemanip -- chmod 4750 /tmp/ptest/source/foo
    incus exec filemanip -- touch -d @1000000000 /tmp/ptest/source/foo
    incus file pull -r filemanip/tmp/ptest/source "${TEST_DIR}"/dest
    incus file create --type=directory filemanip2/dest
    incus file copy -r filemanip/tmp/ptest/source filemanip2/dest

    [ "$(cat "${TEST_DIR}"/dest/source/foo)" = "foo" ]
    [ "$(cat "${TEST_DIR}"/dest/source/bar)" = "bar" ]
    [ "$(incus file pull filemanip2/dest/source/foo -)" = "foo" ]
    [ "$(incus file pull filemanip2/dest/source/bar -)" = "bar" ]

    # Without --archive, ownership isn't preserved but permissions are.
    [ "$(stat -c "%u" "${TEST_DIR}"/dest/source)" = "$(id -u)" ]
    [ "$(stat -c "%g" "${TEST_DIR}"/dest/source)" = "$(id -g)" ]
    [ "$(stat -c "%a" "${TEST_DIR}"/dest/source)" = "755" ]
    [ "$(stat -c "%u" "${TEST_DIR}"/dest/source/foo)" = "$(id -u)" ]
    [ "$(stat -c "%a" "${TEST_DIR}"/dest/source/foo)" = "750" ]
    [ "$(incus exec filemanip2 -- stat -c "%u" /dest/source)" = "$(id -u)" ]
    [ "$(incus exec filemanip2 -- stat -c "%g" /dest/source)" = "$(id -g)" ]
    [ "$(incus exec filemanip2 -- stat -c "%a" /dest/source)" = "755" ]
    [ "$(incus exec filemanip2 -- stat -c "%u" /dest/source/foo)" = "$(id -u)" ]
    [ "$(incus exec filemanip2 -- stat -c "%a" /dest/source/foo)" = "750" ]
    rm -rf "${TEST_DIR}"/dest

    # With --archive, ownership, timestamps and special mode bits are preserved.
    mkdir "${TEST_DIR}"/dest
    incus file pull -a filemanip/tmp/ptest/source "${TEST_DIR}"/dest
    incus file delete -f filemanip2/dest
    incus file create --type=directory filemanip2/dest
    incus file copy -a filemanip/tmp/ptest/source filemanip2/dest

    [ "$(stat -c "%u" "${TEST_DIR}"/dest/source)" = "0" ]
    [ "$(stat -c "%g" "${TEST_DIR}"/dest/source)" = "0" ]
    [ "$(stat -c "%a" "${TEST_DIR}"/dest/source)" = "755" ]
    [ "$(stat -c "%u" "${TEST_DIR}"/dest/source/foo)" = "1000" ]
    [ "$(stat -c "%g" "${TEST_DIR}"/dest/source/foo)" = "1000" ]
    [ "$(stat -c "%a" "${TEST_DIR}"/dest/source/foo)" = "4750" ]
    [ "$(stat -c "%Y" "${TEST_DIR}"/dest/source/foo)" = "1000000000" ]
    [ "$(incus exec filemanip2 -- stat -c "%u" /dest/source)" = "0" ]
    [ "$(incus exec filemanip2 -- stat -c "%g" /dest/source)" = "0" ]
    [ "$(incus exec filemanip2 -- stat -c "%a" /dest/source)" = "755" ]
    [ "$(incus exec filemanip2 -- stat -c "%u" /dest/source/foo)" = "1000" ]
    [ "$(incus exec filemanip2 -- stat -c "%g" /dest/source/foo)" = "1000" ]
    [ "$(incus exec filemanip2 -- stat -c "%a" /dest/source/foo)" = "4750" ]
    [ "$(incus exec filemanip2 -- stat -c "%Y" /dest/source/foo)" = "1000000000" ]

    incus file push -p "${TEST_DIR}"/source/foo filemanip/tmp/this/is/a/nonexistent/directory/
    incus file pull local:filemanip/tmp/this/is/a/nonexistent/directory/foo "${TEST_DIR}"
    [ "$(cat "${TEST_DIR}"/foo)" = "foo" ]
    incus file copy -p filemanip/tmp/this/is/a/nonexistent/directory/foo filemanip2/tmp/this/is/another/nonexistent/directory/
    [ "$(incus file pull filemanip2/tmp/this/is/another/nonexistent/directory/foo -)" = "foo" ]

    incus file push -p "${TEST_DIR}"/source/foo filemanip/.
    [ "$(incus exec filemanip -- cat /foo)" = "foo" ]

    incus file push -p "${TEST_DIR}"/source/foo filemanip/A/B/C/D/
    [ "$(incus exec filemanip -- cat /A/B/C/D/foo)" = "foo" ]

    if [ "$(storage_backend "$INCUS_DIR")" != "lvm" ]; then
        incus launch testimage idmap -c "raw.idmap=both 0 0"
        [ "$(stat -c %u "${INCUS_DIR}/containers/test_idmap/rootfs")" = "0" ]
        incus delete idmap --force
    fi


    # Test incus file create.

    # Create a new empty file.
    incus file create filemanip/tmp/create-test
    [ -z "$(incus exec filemanip -- cat /tmp/create-test)" ]

    # This fails because the parent directory doesn't exist.
    ! incus file create filemanip/tmp/create-test-dir/foo || false

    # Create foo along with the parent directory.
    incus file create --create-dirs filemanip/tmp/create-test-dir/foo
    [ -z "$(incus exec filemanip -- cat /tmp/create-test-dir/foo)" ]

    # Create directory using --type flag.
    incus file create --type=directory filemanip/tmp/create-test-dir/sub-dir
    incus exec filemanip -- test -d /tmp/create-test-dir/sub-dir

    # Create directory using trailing "/".
    incus file create filemanip/tmp/create-test-dir/sub-dir-1/
    incus exec filemanip -- test -d /tmp/create-test-dir/sub-dir-1

    # Create symlink.
    incus file create --type=symlink filemanip/tmp/create-symlink foo
    [ "$(incus exec filemanip -- readlink /tmp/create-symlink)" = "foo" ]


    # Test all sorts of option combinations for `incus file pull`.

    echo barqux | incus file push - filemanip/tmp/foo
    [ "$(incus file pull filemanip/tmp/foo -)" = "barqux" ]

    # Create a directory and play with our options.
    incus file create --type=directory filemanip/tmp/bar
    incus file create --type=symlink filemanip/tmp/bar/baz /tmp/foo
    # -r doesn’t dereference.
    file_check_pull_noderef_dir -r /tmp/bar baz /tmp/foo
    # -rP doesn’t dereference.
    file_check_pull_noderef_dir -rP /tmp/bar baz /tmp/foo
    # -rH doesn’t dereference.
    file_check_pull_noderef_dir -rH /tmp/bar baz /tmp/foo
    # -rL does dereference.
    file_check_pull_deref_dir -rL /tmp/bar baz barqux
    incus file delete -f filemanip/tmp/bar

    # Create a symlink and play with our options.
    incus file create --type=symlink filemanip/tmp/bar /tmp/foo
    # Pulling to stdout must dereference the symlink...
    [ "$(incus file pull filemanip/tmp/bar -)" = "barqux" ]
    # ... even if we passed -r.
    [ "$(incus file pull -r filemanip/tmp/bar -)" = "barqux" ]
    # -r doesn’t dereference.
    file_check_pull_noderef -r /tmp/bar /tmp/foo
    # -P doesn’t dereference.
    file_check_pull_noderef -P /tmp/bar /tmp/foo
    # -H does dereference.
    file_check_pull_deref -H /tmp/bar barqux
    # -L does dereference.
    file_check_pull_deref -L /tmp/bar barqux
    incus file delete filemanip/tmp/bar

    # Create a symlink to a directory and play with our options.
    incus file create --type=directory filemanip/tmp/bar
    incus file create --type=symlink filemanip/tmp/bar/baz /tmp/foo
    incus file create --type=symlink filemanip/tmp/qux /tmp/bar
    # -r doesn’t dereference...
    file_check_pull_noderef -r /tmp/qux /tmp/bar
    # ... except if we add a trailing `/`, in which case the first level is followed.
    file_check_pull_noderef_dir -r /tmp/qux/ baz /tmp/foo
    # -P doesn’t dereference.
    file_check_pull_noderef -P /tmp/qux /tmp/bar
    # -rP doesn’t dereference...
    file_check_pull_noderef -rP /tmp/qux /tmp/bar
    # ... except if we add a trailing `/`, in which case the first level is followed.
    file_check_pull_noderef_dir -rP /tmp/qux/ baz /tmp/foo
    # -rH does dereference the first level...
    file_check_pull_noderef_dir -rH /tmp/qux baz /tmp/foo
    # ... and so does adding a trailing `/`.
    file_check_pull_noderef_dir -rH /tmp/qux/ baz /tmp/foo
    # -rL does dereference all levels...
    file_check_pull_deref_dir -rL /tmp/qux baz barqux
    # ... and so does adding a trailing `/`.
    file_check_pull_deref_dir -rL /tmp/qux/ baz barqux

    # Asking to pull something ending with `/` which it not a directory leads to an error.
    ! incus file pull filemanip/tmp/foo/ - || false


    # Test all sorts of option combinations for `incus file push` and `incus file copy`.

    mkdir "${TEST_DIR}/tmp"
    echo barqux > "${TEST_DIR}/tmp/foo"
    incus file push -a "${TEST_DIR}/tmp/foo" filemanip/tmp/foo
    echo barqux | incus file push -p - "filemanip${TEST_DIR}/tmp/foo"

    # Create a directory and play with our options.
    mkdir "${TEST_DIR}/tmp/bar"
    ln -s "${TEST_DIR}/tmp/foo" "${TEST_DIR}/tmp/bar/baz"
    # -r doesn’t dereference.
    file_check_push_noderef_dir -r /tmp/bar baz /tmp/foo
    # -rP doesn’t dereference.
    file_check_push_noderef_dir -rP /tmp/bar baz /tmp/foo
    # -rH doesn’t dereference.
    file_check_push_noderef_dir -rH /tmp/bar baz /tmp/foo
    # -rL does dereference.
    file_check_push_deref_dir -rL /tmp/bar baz barqux
    rm -rf "${TEST_DIR}/tmp/bar"

    # Create a symlink and play with our options.
    ln -s "${TEST_DIR}/tmp/foo" "${TEST_DIR}/tmp/bar"
    incus file create --type=symlink "filemanip${TEST_DIR}/tmp/bar" "${TEST_DIR}/tmp/foo"
    # -r doesn’t dereference.
    file_check_push_noderef -r /tmp/bar /tmp/foo
    # -P doesn’t dereference.
    file_check_push_noderef -P /tmp/bar /tmp/foo
    # -H does dereference.
    file_check_push_deref -H /tmp/bar barqux
    # -L does dereference.
    file_check_push_deref -L /tmp/bar barqux
    rm -rf "${TEST_DIR}/tmp/bar"
    incus file delete "filemanip${TEST_DIR}/tmp/bar"

    # Create a symlink to a directory and play with our options.
    mkdir "${TEST_DIR}/tmp/bar"
    incus file create --type=directory "filemanip${TEST_DIR}/tmp/bar"
    ln -s "${TEST_DIR}/tmp/foo" "${TEST_DIR}/tmp/bar/baz"
    incus file create --type=symlink "filemanip${TEST_DIR}/tmp/bar/baz" "${TEST_DIR}/tmp/foo"
    ln -s "${TEST_DIR}/tmp/bar" "${TEST_DIR}/tmp/qux"
    incus file create --type=symlink "filemanip${TEST_DIR}/tmp/qux" "${TEST_DIR}/tmp/bar"
    # -r doesn’t dereference...
    file_check_push_noderef -r /tmp/qux /tmp/bar
    # ... except if we add a trailing `/`, in which case the first level is followed.
    file_check_push_noderef_dir -r /tmp/qux/ baz /tmp/foo
    # -P doesn’t dereference.
    file_check_push_noderef -P /tmp/qux /tmp/bar
    # -rP doesn’t dereference...
    file_check_push_noderef -rP /tmp/qux /tmp/bar
    # ... except if we add a trailing `/`, in which case the first level is followed.
    file_check_push_noderef_dir -rP /tmp/qux/ baz /tmp/foo
    # -rH does dereference the first level...
    file_check_push_noderef_dir -rH /tmp/qux baz /tmp/foo
    # ... and so does adding a trailing `/`.
    file_check_push_noderef_dir -rH /tmp/qux/ baz /tmp/foo
    # -rL does dereference all levels...
    file_check_push_deref_dir -rL /tmp/qux baz barqux
    # ... and so does adding a trailing `/`.
    file_check_push_deref_dir -rL /tmp/qux/ baz barqux


    # Test consecutive pulls.

    rm -rf "${TEST_DIR}/tmp/foo"
    mkdir "${TEST_DIR}/tmp/foo"
    incus file delete -f filemanip/tmp/bar
    incus file create --type=directory filemanip/tmp/bar
    incus file create --type=directory filemanip/tmp/baz
    incus file create filemanip/tmp/bar/one
    incus file create filemanip/tmp/bar/two
    echo xxx | incus file push - filemanip/tmp/baz/one

    # One dotted, one non-dotted, no overlap.
    incus file pull -r filemanip/tmp/bar/. filemanip/tmp/baz/ "${TEST_DIR}/tmp/foo"
    [ -f "${TEST_DIR}/tmp/foo/one" ]
    [ -f "${TEST_DIR}/tmp/foo/two" ]
    [ -f "${TEST_DIR}/tmp/foo/baz/one" ]

    # Two dotted, overlapping.
    rm -rf "${TEST_DIR}/tmp/foo"
    mkdir "${TEST_DIR}/tmp/foo"
    incus file pull -r filemanip/tmp/bar/. filemanip/tmp/baz/. "${TEST_DIR}/tmp/foo"
    [ -f "${TEST_DIR}/tmp/foo/one" ]
    [ -f "${TEST_DIR}/tmp/foo/two" ]
    [ "$(cat "${TEST_DIR}/tmp/foo/one")" = xxx ]

    # File/directory overlap.
    rm -rf "${TEST_DIR}/tmp/foo"
    mkdir "${TEST_DIR}/tmp/foo"
    incus file delete -f filemanip/tmp/bar
    incus file create -p --type=directory filemanip/tmp/bar/one
    ! incus file pull -r filemanip/tmp/baz/. filemanip/tmp/bar/. "${TEST_DIR}/tmp/foo" || false
    # To mimic cp, the operation must have a leftover file.
    [ -f "${TEST_DIR}/tmp/foo/one" ]

    # Directory merging.
    rm -rf "${TEST_DIR}/tmp/foo"
    mkdir "${TEST_DIR}/tmp/foo"
    incus file delete -f filemanip/tmp/baz
    incus file create -p --type=directory filemanip/tmp/baz/one
    incus file create filemanip/tmp/bar/one/foo
    incus file create filemanip/tmp/bar/one/bar
    echo xxx | incus file push - filemanip/tmp/baz/one/foo
    incus file pull -r filemanip/tmp/bar/. filemanip/tmp/baz/. "${TEST_DIR}/tmp/foo"
    [ -f "${TEST_DIR}/tmp/foo/one/foo" ]
    [ -f "${TEST_DIR}/tmp/foo/one/bar" ]
    [ "$(cat "${TEST_DIR}/tmp/foo/one/foo")" = xxx ]

    # Directory stacking.
    rm -rf "${TEST_DIR}/tmp/foo"
    mkdir "${TEST_DIR}/tmp/foo"
    incus file delete -f filemanip/tmp/baz
    incus file pull -r filemanip/tmp/bar/one "${TEST_DIR}/tmp/foo/one"
    incus file pull -r filemanip/tmp/bar/one "${TEST_DIR}/tmp/foo/one"
    [ -f "${TEST_DIR}/tmp/foo/one/foo" ]
    [ -f "${TEST_DIR}/tmp/foo/one/bar" ]
    [ -f "${TEST_DIR}/tmp/foo/one/one/foo" ]
    [ -f "${TEST_DIR}/tmp/foo/one/one/bar" ]


    # Test consecutive pushes.

    incus file delete filemanip/tmp/foo
    rm -rf "${TEST_DIR}/tmp/bar"
    incus file create --type=directory filemanip/tmp/foo
    mkdir "${TEST_DIR}/tmp/bar" "${TEST_DIR}/tmp/baz"
    touch "${TEST_DIR}/tmp/bar/one" "${TEST_DIR}/tmp/bar/two"
    echo xxx > "${TEST_DIR}/tmp/baz/one"

    # One dotted, one non-dotted, no overlap.
    incus file push -r "${TEST_DIR}/tmp/bar/." "${TEST_DIR}/tmp/baz/" filemanip/tmp/foo
    incus exec filemanip -- [ -f /tmp/foo/one ]
    incus exec filemanip -- [ -f /tmp/foo/two ]
    incus exec filemanip -- [ -f /tmp/foo/baz/one ]

    # Two dotted, overlapping.
    incus file delete -f filemanip/tmp/foo
    incus file create --type=directory filemanip/tmp/foo
    incus file push -r "${TEST_DIR}/tmp/bar/." "${TEST_DIR}/tmp/baz/." filemanip/tmp/foo
    incus exec filemanip -- [ -f /tmp/foo/one ]
    incus exec filemanip -- [ -f /tmp/foo/two ]
    [ "$(incus file pull filemanip/tmp/foo/one -)" = xxx ]

    # File/directory overlap.
    incus file delete -f filemanip/tmp/foo
    incus file create --type=directory filemanip/tmp/foo
    rm -rf "${TEST_DIR}/tmp/bar"
    mkdir -p "${TEST_DIR}/tmp/bar/one"
    ! incus file push -r "${TEST_DIR}/tmp/baz/." "${TEST_DIR}/tmp/bar/." filemanip/tmp/foo || false
    # To mimic cp, the operation must have a leftover file.
    incus exec filemanip -- [ -f /tmp/foo/one ]

    # Directory merging.
    incus file delete -f filemanip/tmp/foo
    incus file create --type=directory filemanip/tmp/foo
    rm -rf "${TEST_DIR}/tmp/baz"
    mkdir -p "${TEST_DIR}/tmp/baz/one"
    touch "${TEST_DIR}/tmp/bar/one/foo" "${TEST_DIR}/tmp/bar/one/bar"
    echo xxx > "${TEST_DIR}/tmp/baz/one/foo"
    incus file push -r "${TEST_DIR}/tmp/bar/." "${TEST_DIR}/tmp/baz/." filemanip/tmp/foo
    incus exec filemanip -- [ -f /tmp/foo/one/foo ]
    incus exec filemanip -- [ -f /tmp/foo/one/bar ]
    [ "$(incus file pull filemanip/tmp/foo/one/foo -)" = xxx ]

    # Directory stacking.
    incus file delete -f filemanip/tmp/foo
    incus file create --type=directory filemanip/tmp/foo
    rm -rf "${TEST_DIR}/tmp/baz"
    incus file push -r "${TEST_DIR}/tmp/bar/one" filemanip/tmp/foo/one
    incus file push -r "${TEST_DIR}/tmp/bar/one" filemanip/tmp/foo/one
    incus exec filemanip -- [ -f /tmp/foo/one/foo ]
    incus exec filemanip -- [ -f /tmp/foo/one/bar ]
    incus exec filemanip -- [ -f /tmp/foo/one/one/foo ]
    incus exec filemanip -- [ -f /tmp/foo/one/one/bar ]

    # Test `incus file copy` edge cases.
    incus launch testimage filemanip3
    echo "foobar" | incus file push - filemanip/tmp/first
    incus exec filemanip2 -- truncate -s 64M /tmp/second
    ! incus file copy filemanip/tmp/first filemanip2/tmp/second filemanip3/dir || false
    incus exec filemanip3 -- [ ! -e /dir ]
    incus file copy -p filemanip/tmp/first filemanip2/tmp/second filemanip3/dir
    incus exec filemanip3 -- [ -d /dir ]
    incus exec filemanip3 -- [ -f /dir/first ]
    incus exec filemanip3 -- [ -f /dir/second ]
    incus file delete filemanip3/dir/first
    incus file delete filemanip3/dir/second
    incus exec filemanip -- chown 100:200 /tmp/first
    incus exec filemanip -- chmod 4775 /tmp/first
    incus exec filemanip2 -- chown 300:400 /tmp/second
    incus exec filemanip2 -- chmod 600 /tmp/second
    incus file copy filemanip/tmp/first filemanip2/tmp/second filemanip3/dir
    [ "$(incus exec filemanip3 -- stat -c "%u" /dir/first)" = "0" ]
    [ "$(incus exec filemanip3 -- stat -c "%g" /dir/first)" = "0" ]
    [ "$(incus exec filemanip3 -- stat -c "%a" /dir/first)" = "755" ]
    [ "$(incus exec filemanip3 -- stat -c "%u" /dir/second)" = "0" ]
    [ "$(incus exec filemanip3 -- stat -c "%g" /dir/second)" = "0" ]
    [ "$(incus exec filemanip3 -- stat -c "%a" /dir/second)" = "600" ]
    incus file copy -a filemanip/tmp/first filemanip2/tmp/second filemanip3/dir
    [ "$(incus exec filemanip3 -- stat -c "%u" /dir/first)" = "100" ]
    [ "$(incus exec filemanip3 -- stat -c "%g" /dir/first)" = "200" ]
    [ "$(incus exec filemanip3 -- stat -c "%a" /dir/first)" = "4775" ]
    [ "$(incus exec filemanip3 -- stat -c "%u" /dir/second)" = "300" ]
    [ "$(incus exec filemanip3 -- stat -c "%g" /dir/second)" = "400" ]
    [ "$(incus exec filemanip3 -- stat -c "%a" /dir/second)" = "600" ]

    # A failing push must not leave the copy hanging.
    ! timeout 60 incus file copy --mode bad filemanip2/tmp/second filemanip3/dir/bad || false

    # A recursive copy can be repeated and merges into existing directories.
    incus exec filemanip -- mkdir -p /tmp/copydir/sub
    incus exec filemanip -- touch /tmp/copydir/file /tmp/copydir/sub/file
    incus file copy -r --uid 100 --gid 200 filemanip/tmp/copydir filemanip3/dir/
    incus file copy -r filemanip/tmp/copydir filemanip3/dir/
    incus file copy -r filemanip/tmp/copydir/. filemanip3/dir
    incus exec filemanip3 -- [ -f /dir/copydir/sub/file ]
    incus exec filemanip3 -- [ -f /dir/sub/file ]
    [ "$(incus exec filemanip3 -- stat -c "%u:%g" /dir/copydir)" = "100:200" ]
    [ "$(incus exec filemanip3 -- stat -c "%u:%g" /dir/copydir/sub)" = "100:200" ]
    ! incus file copy -r filemanip/tmp/copydir/. filemanip3/dir/first || false

    # Copying within an instance is refused.
    ! incus file copy -r filemanip/tmp/copydir filemanip/tmp/copydir/sub || false
    ! incus file copy filemanip/tmp/first filemanip/tmp/third || false
    incus exec filemanip -- [ ! -e /tmp/third ]
    incus exec filemanip -- [ ! -e /tmp/copydir/sub/copydir ]

    # Test incus file list.
    incus file delete -f filemanip/tmp/foo
    incus file create --type=directory filemanip/tmp/foo
    incus file create filemanip/tmp/foo/file
    incus file create --type=directory filemanip/tmp/foo/dir
    incus file create --type=symlink filemanip/tmp/foo/link file
    [ "$(incus file list filemanip/tmp/foo --format csv -c nt)" = "$(printf 'dir,directory\nfile,file\nlink,symlink')" ]
    [ "$(incus file ls filemanip/tmp/foo/link --format csv -c ntug)" = "link,symlink,0,0" ]
    [ "$(incus file list filemanip/tmp/foo/dir --format json | jq length)" = "0" ]
    [ "$(incus file list filemanip/tmp/foo --format json | jq -r '.[1].mode')" = "0644" ]
    ! incus file list filemanip/tmp/missing || false

    # Test incus file info.
    incus file info filemanip/tmp/foo/file --project=test | grep -xF "Type: file"
    incus file info filemanip/tmp/foo/dir --project=test | grep -xF "Type: directory"
    incus file info filemanip/tmp/foo/link --project=test | grep -xF "Target: file"
    incus file info -L filemanip/tmp/foo/link --project=test | grep -xF "Type: file"
    incus file create --type=symlink filemanip/tmp/foo/dangling missing --project=test
    incus file info filemanip/tmp/foo/dangling --project=test
    ! incus file info -L filemanip/tmp/foo/dangling --project=test || false
    incus file delete filemanip/tmp/foo/dangling --project=test
    incus file info filemanip/tmp/foo/file --project=test | grep -xF "Mode: 0644"
    ! incus file info filemanip/tmp/missing --project=test || false

    # Test SFTP functionality.
    cmd=$(
        unset -f incus
        command -v incus
    )

    ! incus file mount doesnotexist || false

    $cmd file mount filemanip --listen=127.0.0.1:2022 --no-auth &
    mountPID=$!
    sleep 1

    output=$(curl -s -S --insecure sftp://127.0.0.1:2022/foo || true)
    kill -9 ${mountPID}
    incus delete filemanip filemanip2 filemanip3 -f
    [ "$output" = "foo" ]

    rm -rf "${TEST_DIR}/source"
    rm -rf "${TEST_DIR}/dest"
    rm -rf "${TEST_DIR}/tmp"
    incus project switch default
    incus project delete test
}
