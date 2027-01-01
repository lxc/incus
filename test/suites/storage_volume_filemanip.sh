volfile_check_pull_noderef() {
    incus storage volume file pull "$1" "$2" "vol1$3" "${TEST_DIR}/tmpfile"
    [ -h "${TEST_DIR}/tmpfile" ]
    [ "$(readlink "${TEST_DIR}/tmpfile")" = "$4" ]
    rm "${TEST_DIR}/tmpfile"
}

volfile_check_push_noderef() {
    incus storage volume file push "$1" "${TEST_DIR}$2" "$3" vol1/tmpfile
    incus storage volume file pull -P "$3" vol1/tmpfile "${TEST_DIR}/tmpfile"
    [ -h "${TEST_DIR}/tmpfile" ]
    [ "$(readlink "${TEST_DIR}/tmpfile")" = "${TEST_DIR}$4" ]
    incus storage volume file delete "$3" vol1/tmpfile
    rm "${TEST_DIR}/tmpfile"
    incus storage volume file push -a "${TEST_DIR}$2" "$3" vol1/tmpfile
    incus storage volume file copy "$1" "$3" vol1/tmpfile "$3" vol2/tmpfile2
    incus storage volume file pull -P "$3" vol2/tmpfile2 "${TEST_DIR}/tmpfile"
    [ -h "${TEST_DIR}/tmpfile" ]
    [ "$(readlink "${TEST_DIR}/tmpfile")" = "${TEST_DIR}$4" ]
    incus storage volume file delete "$3" vol1/tmpfile
    incus storage volume file delete "$3" vol2/tmpfile2
    rm "${TEST_DIR}/tmpfile"
}

volfile_check_pull_deref() {
    incus storage volume file pull "$1" "$2" "vol1$3" "${TEST_DIR}/tmpfile"
    [ ! -h "${TEST_DIR}/tmpfile" ]
    [ "$(cat "${TEST_DIR}/tmpfile")" = "$4" ]
    rm "${TEST_DIR}/tmpfile"
}

volfile_check_push_deref() {
    incus storage volume file push "$1" "${TEST_DIR}$2" "$3" vol1/tmpfile
    incus storage volume file pull -P "$3" vol1/tmpfile "${TEST_DIR}/tmpfile"
    [ ! -h "${TEST_DIR}/tmpfile" ]
    [ "$(cat "${TEST_DIR}/tmpfile")" = "$4" ]
    incus storage volume file delete "$3" vol1/tmpfile
    rm "${TEST_DIR}/tmpfile"
    incus storage volume file push -a "${TEST_DIR}$2" "$3" vol1/tmpfile
    incus storage volume file copy "$1" "$3" vol1/tmpfile "$3" vol2/tmpfile2
    incus storage volume file pull -P "$3" vol2/tmpfile2 "${TEST_DIR}/tmpfile"
    [ ! -h "${TEST_DIR}/tmpfile" ]
    [ "$(cat "${TEST_DIR}/tmpfile")" = "$4" ]
    incus storage volume file delete "$3" vol1/tmpfile
    incus storage volume file delete "$3" vol2/tmpfile2
    rm "${TEST_DIR}/tmpfile"
}

volfile_check_pull_noderef_dir() {
    incus storage volume file pull "$1" "$2" "vol1$3" "${TEST_DIR}/tmpdir"
    [ -h "${TEST_DIR}/tmpdir/$4" ]
    [ "$(readlink "${TEST_DIR}/tmpdir/$4")" = "$5" ]
    rm -rf "${TEST_DIR}/tmpdir"
}

volfile_check_push_noderef_dir() {
    incus storage volume file push "$1" "${TEST_DIR}$2" "$3" vol1/tmpdir
    incus storage volume file pull -rP "$3" vol1/tmpdir "${TEST_DIR}/tmpdir"
    [ -h "${TEST_DIR}/tmpdir/$4" ]
    [ "$(readlink "${TEST_DIR}/tmpdir/$4")" = "${TEST_DIR}$5" ]
    incus storage volume file delete -f "$3" vol1/tmpdir
    rm -rf "${TEST_DIR}/tmpdir"
    incus storage volume file push -a "${TEST_DIR}$2" "$3" vol1/tmpdir
    incus storage volume file copy "$1" "$3" vol1/tmpdir "$3" vol2/tmpdir2
    incus storage volume file pull -rP "$3" vol2/tmpdir2 "${TEST_DIR}/tmpdir"
    [ -h "${TEST_DIR}/tmpdir/$4" ]
    [ "$(readlink "${TEST_DIR}/tmpdir/$4")" = "${TEST_DIR}$5" ]
    incus storage volume file delete -f "$3" vol1/tmpdir
    incus storage volume file delete -f "$3" vol2/tmpdir2
    rm -rf "${TEST_DIR}/tmpdir"
}

volfile_check_pull_deref_dir() {
    incus storage volume file pull "$1" "$2" "vol1$3" "${TEST_DIR}/tmpdir"
    [ ! -h "${TEST_DIR}/tmpdir/$4" ]
    [ "$(cat "${TEST_DIR}/tmpdir/$4")" = "$5" ]
    rm -rf "${TEST_DIR}/tmpdir"
}

volfile_check_push_deref_dir() {
    incus storage volume file push "$1" "${TEST_DIR}$2" "$3" vol1/tmpdir
    incus storage volume file pull -rP "$3" vol1/tmpdir "${TEST_DIR}/tmpdir"
    [ ! -h "${TEST_DIR}/tmpdir/$4" ]
    [ "$(cat "${TEST_DIR}/tmpdir/$4")" = "$5" ]
    incus storage volume file delete -f "$3" vol1/tmpdir
    rm -rf "${TEST_DIR}/tmpdir"
    incus storage volume file push -a "${TEST_DIR}$2" "$3" vol1/tmpdir
    incus storage volume file copy "$1" "$3" vol1/tmpdir "$3" vol2/tmpdir2
    incus storage volume file pull -rP "$3" vol2/tmpdir2 "${TEST_DIR}/tmpdir"
    [ ! -h "${TEST_DIR}/tmpdir/$4" ]
    [ "$(cat "${TEST_DIR}/tmpdir/$4")" = "$5" ]
    incus storage volume file delete -f "$3" vol1/tmpdir
    incus storage volume file delete -f "$3" vol2/tmpdir2
    rm -rf "${TEST_DIR}/tmpdir"
}

test_storage_volume_filemanip() {
    # Workaround for shellcheck getting confused by "cd"
    set -e
    ensure_import_testimage
    ensure_has_localhost_remote "${INCUS_ADDR}"

    echo "test" > "${TEST_DIR}"/filemanip

    incus project create test -c features.profiles=false -c features.images=false -c features.storage.volumes=false
    incus project switch test
    incus launch testimage filemanip
    pool="incustest-$(basename "${INCUS_DIR}")"
    incus storage volume create "${pool}" vol1

    # Files pushed right after the volume gets shifted must be owned by the container's root.
    incus storage volume file push "${TEST_DIR}"/filemanip "${pool}" vol1/pre-shift
    incus storage volume attach "${pool}" vol1 filemanip vol1 /v1
    incus storage volume file push "${TEST_DIR}"/filemanip "${pool}" vol1/post-shift
    [ "$(incus exec filemanip -- stat -c "%u:%g" /v1/pre-shift)" = "0:0" ]
    [ "$(incus exec filemanip -- stat -c "%u:%g" /v1/post-shift)" = "0:0" ]
    incus storage volume file delete "${pool}" vol1/pre-shift
    incus storage volume file delete "${pool}" vol1/post-shift

    # missing files should return 404
    err=$(my_curl -o /dev/null -w "%{http_code}" -X GET "https://${INCUS_ADDR}/1.0/instances/filemanip/files?path=/tmp/foo")
    [ "${err}" -eq "404" ]

    # Test storage volume {push|pull} -r
    mkdir "${TEST_DIR}"/source
    mkdir "${TEST_DIR}"/source/another_level
    chown 1000:1000 "${TEST_DIR}"/source/another_level
    echo "foo" > "${TEST_DIR}"/source/foo
    echo "bar" > "${TEST_DIR}"/source/bar
    ln -s bar "${TEST_DIR}"/source/baz
    echo "pull" > "${TEST_DIR}"/pull_file

    incus storage volume file push "${TEST_DIR}"/pull_file "${pool}" vol1/pull_file
    incus storage volume file pull "${pool}" vol1/pull_file "${TEST_DIR}"/pull_test
    [ "$(cat "${TEST_DIR}"/pull_test)" = "pull" ]

    # Without --archive, ownership isn't preserved but permissions are.
    incus storage volume file push -p -r "${TEST_DIR}"/source "${pool}" vol1/tmp/ptest/source

    [ "$(incus exec filemanip -- stat -c "%u" /v1/tmp/ptest/source)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%g" /v1/tmp/ptest/source)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%u" /v1/tmp/ptest/source/another_level)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%g" /v1/tmp/ptest/source/another_level)" = "0" ]
    [ "$(incus exec filemanip -- stat -c "%a" /v1/tmp/ptest/source)" = "755" ]
    [ "$(incus exec filemanip -- readlink /v1/tmp/ptest/source/baz)" = "bar" ]

    incus storage volume file delete -f "${pool}" vol1/tmp/ptest/source

    # With --archive, ownership is preserved.
    incus storage volume file push -p -a "${TEST_DIR}"/source "${pool}" vol1/tmp/ptest/source

    [ "$(incus exec filemanip -- stat -c "%u" /v1/tmp/ptest/source)" = "$(id -u)" ]
    [ "$(incus exec filemanip -- stat -c "%g" /v1/tmp/ptest/source)" = "$(id -g)" ]
    [ "$(incus exec filemanip -- stat -c "%u" /v1/tmp/ptest/source/another_level)" = "1000" ]
    [ "$(incus exec filemanip -- stat -c "%g" /v1/tmp/ptest/source/another_level)" = "1000" ]
    [ "$(incus exec filemanip -- stat -c "%a" /v1/tmp/ptest/source)" = "755" ]
    [ "$(incus exec filemanip -- readlink /v1/tmp/ptest/source/baz)" = "bar" ]

    incus storage volume file delete -f "${pool}" vol1/tmp/ptest/source

    # # This fails because the last command should have removed that directory.
    ! incus exec filemanip -- test -d /v1/tmp/ptest/source || false


    # Test storage volume file create.

    # Create a new empty file.
    incus storage volume file create "${pool}" vol1/tmp/create-test
    [ -z "$(incus exec filemanip -- cat /v1/tmp/create-test)" ]

    # This fails because the parent directory doesn't exist.
    ! incus storage volume file create "${pool}" vol1/tmp/create-test-dir/foo || false

    # Create foo along with the parent directory.
    incus storage volume file create --create-dirs "${pool}" vol1/tmp/create-test-dir/foo
    [ -z "$(incus exec filemanip -- cat /v1/tmp/create-test-dir/foo)" ]

    # Create directory using --type flag.
    incus storage volume file create --type=directory "${pool}" vol1/tmp/create-test-dir/sub-dir
    incus exec filemanip -- test -d /v1/tmp/create-test-dir/sub-dir

    # Create directory using trailing "/".
    incus storage volume file create "${pool}" vol1/tmp/create-test-dir/sub-dir-1/
    incus exec filemanip -- test -d /v1/tmp/create-test-dir/sub-dir-1

    # Create symlink.
    incus storage volume file create --type=symlink "${pool}" vol1/tmp/create-symlink foo
    [ "$(incus exec filemanip -- readlink /v1/tmp/create-symlink)" = "foo" ]


    # Test all sorts of option combinations for `incus storage volume file pull`.

    echo barqux | incus storage volume file push - "${pool}" vol1/tmp/foo
    [ "$(incus storage volume file pull "${pool}" vol1/tmp/foo -)" = "barqux" ]

    # Create a directory and play with our options.
    incus storage volume file create --type=directory "${pool}" vol1/tmp/bar
    incus storage volume file create --type=symlink "${pool}" vol1/tmp/bar/baz /tmp/foo
    # -r doesn’t dereference.
    volfile_check_pull_noderef_dir -r "${pool}" /tmp/bar baz /tmp/foo
    # -rP doesn’t dereference.
    volfile_check_pull_noderef_dir -rP "${pool}" /tmp/bar baz /tmp/foo
    # -rH doesn’t dereference.
    volfile_check_pull_noderef_dir -rH "${pool}" /tmp/bar baz /tmp/foo
    # -rL does dereference.
    volfile_check_pull_deref_dir -rL "${pool}" /tmp/bar baz barqux
    incus storage volume file delete -f "${pool}" vol1/tmp/bar

    # Create a symlink and play with our options.
    incus storage volume file create --type=symlink "${pool}" vol1/tmp/bar /tmp/foo
    # Pulling to stdout must dereference the symlink...
    [ "$(incus storage volume file pull "${pool}" vol1/tmp/bar -)" = "barqux" ]
    # ... even if we passed -r.
    [ "$(incus storage volume file pull -r "${pool}" vol1/tmp/bar -)" = "barqux" ]
    # -r doesn’t dereference.
    volfile_check_pull_noderef -r "${pool}" /tmp/bar /tmp/foo
    # -P doesn’t dereference.
    volfile_check_pull_noderef -P "${pool}" /tmp/bar /tmp/foo
    # -H does dereference.
    volfile_check_pull_deref -H "${pool}" /tmp/bar barqux
    # -L does dereference.
    volfile_check_pull_deref -L "${pool}" /tmp/bar barqux
    incus storage volume file delete "${pool}" vol1/tmp/bar

    # Create a symlink to a directory and play with our options.
    incus storage volume file create --type=directory "${pool}" vol1/tmp/bar
    incus storage volume file create --type=symlink "${pool}" vol1/tmp/bar/baz /tmp/foo
    incus storage volume file create --type=symlink "${pool}" vol1/tmp/qux /tmp/bar
    # -r doesn’t dereference...
    volfile_check_pull_noderef -r "${pool}" /tmp/qux /tmp/bar
    # ... except if we add a trailing `/`, in which case the first level is followed.
    volfile_check_pull_noderef_dir -r "${pool}" /tmp/qux/ baz /tmp/foo
    # -P doesn’t dereference.
    volfile_check_pull_noderef -P "${pool}" /tmp/qux /tmp/bar
    # -rP doesn’t dereference...
    volfile_check_pull_noderef -rP "${pool}" /tmp/qux /tmp/bar
    # ... except if we add a trailing `/`, in which case the first level is followed.
    volfile_check_pull_noderef_dir -rP "${pool}" /tmp/qux/ baz /tmp/foo
    # -rH does dereference the first level...
    volfile_check_pull_noderef_dir -rH "${pool}" /tmp/qux baz /tmp/foo
    # ... and so does adding a trailing `/`.
    volfile_check_pull_noderef_dir -rH "${pool}" /tmp/qux/ baz /tmp/foo
    # -rL does dereference all levels...
    volfile_check_pull_deref_dir -rL "${pool}" /tmp/qux baz barqux
    # ... and so does adding a trailing `/`.
    volfile_check_pull_deref_dir -rL "${pool}" /tmp/qux/ baz barqux

    # Asking to pull something ending with `/` which it not a directory leads to an error.
    ! incus storage volume file pull "${pool}" vol1/tmp/foo/ - || false


    # Test all sorts of option combinations for `incus storage volume file push` and
    # `incus storage volume file copy`.

    incus storage volume create "${pool}" vol2
    mkdir "${TEST_DIR}/tmp"
    echo barqux > "${TEST_DIR}/tmp/foo"
    incus storage volume file push -a "${TEST_DIR}/tmp/foo" "${pool}" vol1/tmp/foo
    echo barqux | incus storage volume file push -p - "${pool}" "vol1${TEST_DIR}/tmp/foo"

    # Create a directory and play with our options.
    mkdir "${TEST_DIR}/tmp/bar"
    ln -s "${TEST_DIR}/tmp/foo" "${TEST_DIR}/tmp/bar/baz"
    # -r doesn’t dereference.
    volfile_check_push_noderef_dir -r /tmp/bar "${pool}" baz /tmp/foo
    # -rP doesn’t dereference.
    volfile_check_push_noderef_dir -rP /tmp/bar "${pool}" baz /tmp/foo
    # -rH doesn’t dereference.
    volfile_check_push_noderef_dir -rH /tmp/bar "${pool}" baz /tmp/foo
    # -rL does dereference.
    volfile_check_push_deref_dir -rL /tmp/bar "${pool}" baz barqux
    rm -rf "${TEST_DIR}/tmp/bar"

    # Create a symlink and play with our options.
    ln -s "${TEST_DIR}/tmp/foo" "${TEST_DIR}/tmp/bar"
    incus storage volume file create --type=symlink "${pool}" "vol1${TEST_DIR}/tmp/bar" "${TEST_DIR}/tmp/foo"
    # -r doesn’t dereference.
    volfile_check_push_noderef -r /tmp/bar "${pool}" /tmp/foo
    # -P doesn’t dereference.
    volfile_check_push_noderef -P /tmp/bar "${pool}" /tmp/foo
    # -H does dereference.
    volfile_check_push_deref -H /tmp/bar "${pool}" barqux
    # -L does dereference.
    volfile_check_push_deref -L /tmp/bar "${pool}" barqux
    rm -rf "${TEST_DIR}/tmp/bar"
    incus storage volume file delete "${pool}" "vol1${TEST_DIR}/tmp/bar"

    # Create a symlink to a directory and play with our options.
    mkdir "${TEST_DIR}/tmp/bar"
    incus storage volume file create --type=directory "${pool}" "vol1${TEST_DIR}/tmp/bar"
    ln -s "${TEST_DIR}/tmp/foo" "${TEST_DIR}/tmp/bar/baz"
    incus storage volume file create --type=symlink "${pool}" "vol1${TEST_DIR}/tmp/bar/baz" "${TEST_DIR}/tmp/foo"
    ln -s "${TEST_DIR}/tmp/bar" "${TEST_DIR}/tmp/qux"
    incus storage volume file create --type=symlink "${pool}" "vol1${TEST_DIR}/tmp/qux" "${TEST_DIR}/tmp/bar"
    # -r doesn’t dereference...
    volfile_check_push_noderef -r /tmp/qux "${pool}" /tmp/bar
    # ... except if we add a trailing `/`, in which case the first level is followed.
    volfile_check_push_noderef_dir -r /tmp/qux/ "${pool}" baz /tmp/foo
    # -P doesn’t dereference.
    volfile_check_push_noderef -P /tmp/qux "${pool}" /tmp/bar
    # -rP doesn’t dereference...
    volfile_check_push_noderef -rP /tmp/qux "${pool}" /tmp/bar
    # ... except if we add a trailing `/`, in which case the first level is followed.
    volfile_check_push_noderef_dir -rP /tmp/qux/ "${pool}" baz /tmp/foo
    # -rH does dereference the first level...
    volfile_check_push_noderef_dir -rH /tmp/qux "${pool}" baz /tmp/foo
    # ... and so does adding a trailing `/`.
    volfile_check_push_noderef_dir -rH /tmp/qux/ "${pool}" baz /tmp/foo
    # -rL does dereference all levels...
    volfile_check_push_deref_dir -rL /tmp/qux "${pool}" baz barqux
    # ... and so does adding a trailing `/`.
    volfile_check_push_deref_dir -rL /tmp/qux/ "${pool}" baz barqux


    # Test `incus file copy` edge cases.
    dd if=/dev/zero bs=1M count=1 status=none | incus storage volume file push - "${pool}" vol1/tmp/1M
    ! incus storage volume file copy "${pool}" vol1/tmp/1M "${pool}" vol2/1M/ || false
    ! incus storage volume file list "${pool}" vol2/1M/ || false
    incus storage volume file copy -p "${pool}" vol1/tmp/1M "${pool}" vol2/tmp/1M/
    [ "$(incus storage volume file list "${pool}" vol2/tmp/1M/ -fcsv -cntmug)" = "1M,file,0644,0,0" ]
    incus storage volume file delete "${pool}" vol2/tmp/1M/1M
    incus storage volume file pull "${pool}" vol1/tmp/1M "${TEST_DIR}/tmp/1M"
    chown 100:200 "${TEST_DIR}/tmp/1M"
    chmod 4775 "${TEST_DIR}/tmp/1M"
    incus storage volume file push -a "${TEST_DIR}/tmp/1M" "${pool}" vol1/tmp/1M
    incus storage volume file copy "${pool}" vol1/tmp/1M "${pool}" vol2/tmp/1M
    [ "$(incus storage volume file list "${pool}" vol2/tmp/1M/ -fcsv -cntmug)" = "1M,file,0755,0,0" ]
    incus storage volume file copy -a "${pool}" vol1/tmp/1M "${pool}" vol2/tmp/1M
    [ "$(incus storage volume file list "${pool}" vol2/tmp/1M/ -fcsv -cntmug)" = "1M,file,4775,100,200" ]
    ! incus storage volume file copy "${pool}" vol1/tmp/1M "${pool}" vol1/tmp/copy || false
    ! incus storage volume file list "${pool}" vol1/tmp/copy || false

    # Test storage volume file list.
    incus storage volume file create --type=directory "${pool}" vol1/tmp/list
    incus storage volume file create "${pool}" vol1/tmp/list/file
    incus storage volume file create --type=directory "${pool}" vol1/tmp/list/dir
    incus storage volume file create --type=symlink "${pool}" vol1/tmp/list/link file
    [ "$(incus storage volume file list "${pool}" vol1/tmp/list --format csv -c nt)" = "$(printf 'dir,directory\nfile,file\nlink,symlink')" ]
    [ "$(incus storage volume file ls "${pool}" vol1/tmp/list/link --format csv -c nt)" = "link,symlink" ]
    [ "$(incus storage volume file list "${pool}" vol1/tmp/list --format json | jq -r '.[1].mode')" = "0644" ]
    ! incus storage volume file list "${pool}" vol1/tmp/missing || false

    # Test storage volume file info.
    incus storage volume file info "${pool}" vol1/tmp/list/file | grep -xF "Type: file"
    incus storage volume file info "${pool}" vol1/tmp/list/dir | grep -xF "Type: directory"
    incus storage volume file info "${pool}" vol1/tmp/list/link | grep -xF "Target: file"
    incus storage volume file info -L "${pool}" vol1/tmp/list/link | grep -xF "Type: file"
    ! incus storage volume file info "${pool}" vol1/tmp/missing || false

    # Test SFTP functionality.

    ! incus storage volume file mount "${pool}" doesnotexist || false
    ! incus storage volume file mount doesnotexist vol1 || false

    incus storage volume file mount "${pool}" vol1 --listen=127.0.0.1:2022 --no-auth &
    mountPID=$!
    sleep 1

    output=$(curl -s -S --insecure sftp://127.0.0.1:2022/pull_file || true)
    kill -9 ${mountPID}
    incus storage volume detach "${pool}" vol1 filemanip
    incus delete filemanip -f
    [ "$output" = "pull" ]

    rm -rf "${TEST_DIR}/source"
    rm -rf "${TEST_DIR}/dest"
    rm -rf "${TEST_DIR}/tmp"
    incus storage volume delete "${pool}" vol1
    incus storage volume delete "${pool}" vol2
    incus project switch default
    incus project delete test
}
