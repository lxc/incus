test_openfga() {
    if ! command -v openfga > /dev/null 2>&1 || ! command -v fga > /dev/null 2>&1; then
        echo "==> SKIP: Missing OpenFGA"
        return
    fi

    incus config set core.https_address "${INCUS_ADDR}"
    ensure_has_localhost_remote "${INCUS_ADDR}"
    ensure_import_testimage

    # Run OIDC server.
    spawn_oidc
    set_oidc user1

    incus config set "oidc.issuer=http://127.0.0.1:$(cat "${TEST_DIR}/oidc.port")/"
    incus config set "oidc.client.id=device"

    BROWSER=curl incus remote add --accept-certificate oidc-openfga "${INCUS_ADDR}" --auth-type oidc
    [ "$(incus info oidc-openfga: | grep ^auth_user_name | sed "s/.*: //g")" = "user1" ]

    # Run the openfga server.
    run_openfga

    # Create store and get store ID.
    OPENFGA_STORE_ID="$(fga store create --name "test" | jq -r '.store.id')"

    # Configure OpenFGA in Incus.
    incus config set "authorization.openfga.api.url=$(fga_address)"
    incus config set "authorization.openfga.api.token=$(fga_token)"
    incus config set "authorization.openfga.store.id=${OPENFGA_STORE_ID}"
    incus config set "authorization.client.oidc=openfga"

    # Wait for initial connection to OpenFGA.
    sleep 1s

    echo "==> Checking permissions for unknown user..."
    user_is_not_server_admin
    user_is_not_server_operator
    user_is_not_server_viewer
    user_is_not_project_admin
    user_is_not_project_operator

    # Give the user the `admin` entitlement on `server:incus`.
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 admin server:incus

    echo "==> Checking permissions for server admin..."
    user_is_server_admin
    user_is_server_operator
    user_is_project_admin
    user_is_project_operator

    # Give the user the `operator` entitlement on `server:incus`.
    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 admin server:incus
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 operator server:incus

    echo "==> Checking permissions for server operator..."
    user_is_not_server_admin
    user_is_server_operator
    user_is_not_project_admin
    user_is_project_operator

    # Give the user the `admin` entitlement on `project:default`.
    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 operator server:incus
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 admin project:default

    echo "==> Checking permissions for project admin..."
    user_is_not_server_admin
    user_is_not_server_operator
    user_is_project_admin
    user_is_project_operator

    # Give the user the `operator` entitlement on `project:default`.
    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 admin project:default
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 operator project:default

    echo "==> Checking permissions for project operator..."
    user_is_not_server_admin
    user_is_not_server_operator
    user_is_not_project_admin
    user_is_project_operator
    user_can_view_inherited_storage_volume
    user_cannot_read_bucket_keys
    user_cannot_export_viewed_instance

    # Shared networks need OVN for features.networks projects.
    if command -v ovn-nbctl > /dev/null 2>&1 && ovn-nbctl --timeout=10 show > /dev/null 2>&1; then
        user_can_view_shared_network
    else
        echo "==> SKIP: OVN not available, skipping shared network test"
    fi

    # Creating instances is enough to follow a backup import, the client also needs the events and the backup its profile.
    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 operator project:default
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 can_create_instances project:default
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 can_view_events project:default
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 can_view profile:default/default
    user_can_import_instance_from_url
    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 can_create_instances project:default
    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 can_view_events project:default
    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 can_view profile:default/default
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 operator project:default

    # Create an instance for testing the "instance -> user" relation.
    incus launch testimage user-foo

    # Change permission to "user" for instance "user-foo"
    # We need to do this after the instance is created, otherwise the instance tuple won't exist in OpenFGA.
    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 operator project:default
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 user instance:default/user-foo

    echo "==> Checking permissions for instance user..."
    user_is_instance_user user-foo # Pass instance name into test as we don't have permission to create one.
    incus delete user-foo --force  # Must clean this up now as subsequent tests assume a clean project.
    user_is_not_server_admin
    user_is_not_server_operator
    user_is_not_project_admin
    user_is_not_project_operator

    echo "==> Checking security tags..."
    fga_tuple_count() {
        fga tuple read --store-id "${OPENFGA_STORE_ID}" "${@}" | jq '.tuples | length'
    }

    # Invalid tags are rejected.
    ! incus init testimage tagged-foo -c security.tags="Bad Tag" || false
    ! incus init testimage tagged-foo -c security.tags="foo,foo" || false

    # Tags are exposed on creation.
    incus init testimage tagged-foo -c security.tags=foo,bar
    [ "$(fga_tuple_count --object instance:default/tagged-foo --relation tag)" = "2" ]
    [ "$(fga_tuple_count --user security_tag:foo --relation tag --object instance:default/tagged-foo)" = "1" ]
    [ "$(fga_tuple_count --user security_tag:bar --relation tag --object instance:default/tagged-foo)" = "1" ]
    [ "$(fga_tuple_count --user server:incus --relation server --object security_tag:foo)" = "1" ]
    [ "$(fga_tuple_count --user server:incus --relation server --object security_tag:bar)" = "1" ]

    # Tags are updated and unused ones pruned.
    incus config set tagged-foo security.tags=foo,baz
    [ "$(fga_tuple_count --object instance:default/tagged-foo --relation tag)" = "2" ]
    [ "$(fga_tuple_count --user security_tag:bar --relation tag --object instance:default/tagged-foo)" = "0" ]
    [ "$(fga_tuple_count --user security_tag:baz --relation tag --object instance:default/tagged-foo)" = "1" ]
    [ "$(fga_tuple_count --user server:incus --relation server --object security_tag:bar)" = "0" ]
    [ "$(fga_tuple_count --user server:incus --relation server --object security_tag:baz)" = "1" ]

    # Tags follow renames.
    incus rename tagged-foo tagged-bar
    [ "$(fga_tuple_count --object instance:default/tagged-foo --relation tag)" = "0" ]
    [ "$(fga_tuple_count --object instance:default/tagged-bar --relation tag)" = "2" ]

    # Tags are removed on unset.
    incus config unset tagged-bar security.tags
    [ "$(fga_tuple_count --object instance:default/tagged-bar --relation tag)" = "0" ]
    [ "$(fga_tuple_count --user server:incus --relation server --object security_tag:foo)" = "0" ]

    # Tags coming from profiles are included and follow profile updates.
    incus profile create tagged
    incus profile set tagged security.tags=prof
    incus profile add tagged-bar tagged
    [ "$(fga_tuple_count --user security_tag:prof --relation tag --object instance:default/tagged-bar)" = "1" ]
    incus profile set tagged security.tags=prof2
    [ "$(fga_tuple_count --user security_tag:prof --relation tag --object instance:default/tagged-bar)" = "0" ]
    [ "$(fga_tuple_count --user security_tag:prof2 --relation tag --object instance:default/tagged-bar)" = "1" ]
    incus profile remove tagged-bar tagged
    [ "$(fga_tuple_count --object instance:default/tagged-bar --relation tag)" = "0" ]
    [ "$(fga_tuple_count --user server:incus --relation server --object security_tag:prof2)" = "0" ]
    incus profile delete tagged

    # Tags are removed on deletion.
    incus config set tagged-bar security.tags=foo
    incus delete tagged-bar
    [ "$(fga_tuple_count --object instance:default/tagged-bar --relation tag)" = "0" ]
    [ "$(fga_tuple_count --user server:incus --relation server --object security_tag:foo)" = "0" ]

    # Unset config keys.
    kill_oidc
    incus config unset oidc.issuer
    incus config unset oidc.client.id
    incus config unset authorization.openfga.api.url
    incus config unset authorization.openfga.api.token
    incus config unset authorization.openfga.store.id
    incus remote remove oidc-openfga

    shutdown_openfga
}

user_can_import_instance_from_url() {
    incus init --empty import-foo
    incus export import-foo "${TEST_DIR}/import-foo.tar.gz"
    incus delete import-foo

    port="$(local_tcp_port)"
    python3 -m http.server --bind 127.0.0.1 --directory "${TEST_DIR}" "${port}" > /dev/null 2>&1 &
    http_pid=$!
    while ! curl -s -o /dev/null "http://127.0.0.1:${port}/"; do
        sleep 0.1
    done

    incus import-url oidc-openfga: "http://127.0.0.1:${port}/import-foo.tar.gz" import-foo
    incus delete import-foo

    kill "${http_pid}"
    rm "${TEST_DIR}/import-foo.tar.gz"
}

user_is_not_server_viewer() {
    # Should still be able to list certificates.
    [ "$(incus config trust list oidc-openfga: -f csv -cf | wc -l)" = 0 ]

    # Cannot see any config.
    ! incus info oidc-openfga: | grep -Fq 'core.https_address' || false
}

user_is_not_server_admin() {
    # Can always see server info (type-bound public access https://openfga.dev/docs/modeling/public-access).
    incus info oidc-openfga: > /dev/null

    # Cannot set any config.
    ! incus config set oidc-openfga: core.proxy_https=https://example.com || false

    # Should still be able to list storage pools but not be able to see any storage pool config or delete.
    [ "$(incus storage list oidc-openfga: -f csv | wc -l)" = 1 ]
    incus storage create test-pool dir
    ! incus storage set oidc-openfga:test-pool rsync.compression=true || false
    ! incus storage show oidc-openfga:test-pool | grep -Fq 'source:' || false
    ! incus storage delete oidc-openfga:test-pool || false
    incus storage delete test-pool

    # Should not be able to create a storage pool.
    ! incus storage create oidc-openfga:test dir || false
}

user_is_not_server_operator() {
    # Should not be able to create a project.
    ! incus project create oidc-openfga:new-project || false
}

user_is_server_admin() {
    # Should be able to see server config.
    incus info oidc-openfga: | grep -Fq 'core.https_address'

    # Should be able to add/remove certificates.
    gen_cert openfga-test
    test_cert_fingerprint="$(cert_fingerprint "${INCUS_CONF}/openfga-test.crt")"
    certificate_add_token="$(incus config trust add oidc-openfga:test --quiet)"
    mv "${INCUS_CONF}/client.crt" "${INCUS_CONF}/client.crt.bak"
    mv "${INCUS_CONF}/client.key" "${INCUS_CONF}/client.key.bak"
    mv "${INCUS_CONF}/openfga-test.crt" "${INCUS_CONF}/client.crt"
    mv "${INCUS_CONF}/openfga-test.key" "${INCUS_CONF}/client.key"
    incus remote add test-remote "${certificate_add_token}"
    mv "${INCUS_CONF}/client.crt.bak" "${INCUS_CONF}/client.crt"
    mv "${INCUS_CONF}/client.key.bak" "${INCUS_CONF}/client.key"
    incus config trust remove "oidc-openfga:${test_cert_fingerprint}"
    incus remote remove test-remote

    # Should be able to create/edit/delete a storage pool.
    incus storage create oidc-openfga:test-pool dir
    incus storage set oidc-openfga:test-pool rsync.compression=true
    incus storage show oidc-openfga:test-pool | grep -Fq 'rsync.compression:'
    incus storage delete oidc-openfga:test-pool
}

user_is_server_operator() {
    # Should be able to see projects.
    incus project list oidc-openfga: -f csv | grep -Fq 'default'

    # Should be able to create/edit/delete resources within a project.
    incus init --empty oidc-openfga:foo
    incus delete oidc-openfga:foo
}

user_is_project_admin() {
    incus project set oidc-openfga:default user.foo bar
    incus project unset oidc-openfga:default user.foo
}

user_is_not_project_admin() {
    ! incus project set oidc-openfga:default user.foo bar || false
    ! incus project unset oidc-openfga:default user.foo || false
}

user_is_project_operator() {
    # Should be able to create/edit/delete project level resources
    incus profile create oidc-openfga:test-profile
    incus profile device add oidc-openfga:test-profile eth0 none
    incus profile delete oidc-openfga:test-profile
    incus network create oidc-openfga:test-network
    incus network set oidc-openfga:test-network bridge.mtu=1500
    incus network delete oidc-openfga:test-network
    incus network acl create oidc-openfga:test-network-acl
    incus network acl delete oidc-openfga:test-network-acl
    incus network zone create oidc-openfga:test-network-zone
    incus network zone delete oidc-openfga:test-network-zone
    pool_name="$(incus storage list oidc-openfga: -f csv | cut -d, -f1)"
    incus storage volume create "oidc-openfga:${pool_name}" test-volume
    incus storage volume delete "oidc-openfga:${pool_name}" test-volume
    incus launch testimage oidc-openfga:operator-foo
    INC_LOCAL='' incus_remote exec oidc-openfga:operator-foo -- echo "bar"
    incus delete oidc-openfga:operator-foo --force
}

user_can_view_inherited_storage_volume() {
    project_name="openfga-inherited-volume"
    pool_name="$(incus storage list oidc-openfga: -f csv | cut -d, -f1)"
    volume_name="openfga-inherited-volume"

    incus project create "${project_name}" -c features.storage.volumes=false
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 operator "project:${project_name}"
    incus storage volume create "oidc-openfga:${pool_name}" "${volume_name}"

    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 operator project:default
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 viewer project:default
    incus storage volume show "oidc-openfga:${pool_name}" "${volume_name}" --project "${project_name}"
    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 viewer project:default
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 operator project:default

    incus storage volume delete "oidc-openfga:${pool_name}" "${volume_name}"
    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 operator "project:${project_name}"
    incus project delete "${project_name}"
}

# GHSA-x8gj-2q73-qr6j and GHSA-pf5w-m8m6-5265: a client that can view a bucket but
# not edit it must not learn the bucket's S3 keys, neither from the key endpoints
# nor embedded in a recursive bucket response. Needs a fine-grained authorizer, so
# it lives here rather than in the TLS-only security_regression suite.
user_cannot_read_bucket_keys() {
    bucket_pool="openfga-bucket-pool"
    bucket_name="openfga-bucket"
    bucket_key="openfga-key"
    bucket_secret="openfgabucketsecretkey00"

    # Buckets need a real filesystem, so back a dir pool with a loop device + ext4.
    loop_file_1=""
    loop_device_1=""
    configure_loop_device loop_file_1 loop_device_1
    mkfs.ext4 "${loop_device_1}"
    bucket_mnt="${TEST_DIR}/openfga-bucket-mnt"
    mkdir "${bucket_mnt}"
    mount "${loop_device_1}" "${bucket_mnt}"
    losetup -d "${loop_device_1}"
    mkdir "${bucket_mnt}/s3"
    incus storage create "${bucket_pool}" dir "source=${bucket_mnt}/s3"
    incus config set core.storage_buckets_address "127.0.0.1:$(local_tcp_port)"

    incus storage bucket create "${bucket_pool}" "${bucket_name}"
    incus storage bucket key create "${bucket_pool}" "${bucket_name}" "${bucket_key}" --secret-key="${bucket_secret}" > /dev/null

    # Make user1 a project viewer: can_view but not can_edit on the bucket.
    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 operator project:default
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 viewer project:default

    # The viewer can see the bucket itself...
    incus storage bucket show "oidc-openfga:${bucket_pool}" "${bucket_name}" > /dev/null

    # ...but GHSA-x8gj-2q73-qr6j: the key endpoints require can_edit and are refused.
    ! incus query "oidc-openfga:/1.0/storage-pools/${bucket_pool}/buckets/${bucket_name}/keys?recursion=1" > /dev/null 2>&1 || false
    ! incus query "oidc-openfga:/1.0/storage-pools/${bucket_pool}/buckets/${bucket_name}/keys/${bucket_key}" > /dev/null 2>&1 || false

    # ...and GHSA-pf5w-m8m6-5265: the recursive bucket view no longer embeds the S3
    # keys for a non-editor, so the secret key must be absent from it.
    ! incus query "oidc-openfga:/1.0/storage-pools/${bucket_pool}/buckets/${bucket_name}?recursion=1" | grep -qF "${bucket_secret}" || false

    # Sanity: an operator (can_edit) does receive the key through recursion, proving
    # the above is the credential being withheld and not an unrelated failure.
    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 viewer project:default
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 operator project:default
    incus query "oidc-openfga:/1.0/storage-pools/${bucket_pool}/buckets/${bucket_name}?recursion=1" | grep -qF "${bucket_secret}"

    incus storage bucket delete "${bucket_pool}" "${bucket_name}"
    incus config unset core.storage_buckets_address
    incus storage delete "${bucket_pool}"
    umount "${bucket_mnt}"
    deconfigure_loop_device "${loop_file_1}" "${loop_device_1}"
}

# A client that can view an instance but not access its content must not get that
# content by publishing or copying it. Needs a fine-grained authorizer, so it lives
# here rather than in the TLS-only security_regression suite.
user_cannot_export_viewed_instance() {
    publish_req='{\"source\": {\"type\": \"instance\", \"name\": \"export-foo\"}}'
    copy_req='{\"name\": \"export-bar\", \"source\": {\"type\": \"copy\", \"source\": \"export-foo\"}}'

    incus init testimage export-foo

    # Make user1 a project viewer who may still create images and instances.
    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 operator project:default
    for relation in viewer can_create_images can_create_instances; do
        fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 "${relation}" project:default
    done

    # The viewer can see the instance...
    incus config show oidc-openfga:export-foo > /dev/null

    # ...but can_view is not enough to publish or copy it.
    ! incus query -X POST -d "${publish_req}" oidc-openfga:/1.0/images || false
    ! incus query -X POST -d "${copy_req}" oidc-openfga:/1.0/instances || false

    # Sanity: an operator (can_manage_backups) gets the same requests through, proving
    # the above is the entitlement being withheld and not an unrelated failure.
    for relation in viewer can_create_images can_create_instances; do
        fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 "${relation}" project:default
    done
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 operator project:default
    fingerprint="$(incus query --wait -X POST -d "${publish_req}" oidc-openfga:/1.0/images | jq -r '.metadata.fingerprint')"
    incus query --wait -X POST -d "${copy_req}" oidc-openfga:/1.0/instances > /dev/null

    incus image delete "${fingerprint}"
    incus delete export-bar
    incus delete export-foo
}

user_can_view_shared_network() {
    project_name="openfga-shared-network"
    network_name="openfga-net"

    # Create the network and a restricted project sharing it.
    incus network create "${network_name}"
    incus project create "${project_name}" -c features.networks=true -c restricted=true -c "restricted.networks.access=${network_name}"

    # Make the user an operator of the new project with no access to the default project.
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 operator "project:${project_name}"
    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 operator project:default

    # Shared network is visible but read-only.
    [ "$(fga query check --store-id "${OPENFGA_STORE_ID}" "project:${project_name}" shared_with "network:default/${network_name}" | jq -r '.allowed')" = "true" ]
    [ "$(fga query check --store-id "${OPENFGA_STORE_ID}" user:user1 can_edit "network:default/${network_name}" | jq -r '.allowed')" = "false" ]
    incus network list oidc-openfga: --project "${project_name}" -f csv | grep -F "${network_name}"
    incus network show "oidc-openfga:${network_name}" --project "${project_name}"
    ! incus network set "oidc-openfga:${network_name}" --project "${project_name}" user.foo=bar || false
    ! incus network delete "oidc-openfga:${network_name}" --project "${project_name}" || false

    # The share only applies when going through the project that the network is shared with.
    [ "$(fga query check --store-id "${OPENFGA_STORE_ID}" user:user1 can_view "network:default/${network_name}" | jq -r '.allowed')" = "false" ]
    ! incus network list oidc-openfga: -f csv | grep -qF "${network_name}" || false
    ! incus network list oidc-openfga: --all-projects -f csv | grep -qF "${network_name}" || false
    ! incus network show "oidc-openfga:${network_name}" || false
    ! incus network list-leases "oidc-openfga:${network_name}" || false
    ! incus network list-allocations oidc-openfga: -f csv | grep -qF "${network_name}" || false

    # Removing the share also removes visibility.
    incus project unset "${project_name}" restricted.networks.access
    [ "$(fga query check --store-id "${OPENFGA_STORE_ID}" "project:${project_name}" shared_with "network:default/${network_name}" | jq -r '.allowed')" = "false" ]
    ! incus network show "oidc-openfga:${network_name}" --project "${project_name}" || false

    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:user1 operator project:default
    fga tuple delete --store-id "${OPENFGA_STORE_ID}" user:user1 operator "project:${project_name}"
    incus project delete "${project_name}"
    incus network delete "${network_name}"
}

user_is_not_project_operator() {
    # Project list will not fail but there will be no output.
    [ "$(incus project list oidc-openfga: -f csv | wc -l)" = 0 ]
    ! incus project show oidc-openfga:default || false

    # Should not be able to see or create any instances.
    incus init testimage c1
    [ "$(incus list oidc-openfga: -f csv | wc -l)" = 0 ]
    [ "$(incus list oidc-openfga: -f csv --all-projects | wc -l)" = 0 ]
    ! incus init testimage oidc-openfga:test-instance || false
    incus delete c1 -f

    # Should not be able to see network allocations.
    [ "$(incus network list-allocations oidc-openfga: -f csv | wc -l)" = 0 ]
    [ "$(incus network list-allocations oidc-openfga: --all-projects -f csv | wc -l)" = 0 ]

    # Should not be able to see or create managed networks.
    [ "$(incus network list oidc-openfga: -f csv managed=true | wc -l)" = 0 ]
    ! incus network create oidc-openfga:test-network || false

    # Should not be able to see or create network ACLs.
    incus network acl create acl1
    [ "$(incus network acl list oidc-openfga: -f csv | wc -l)" = 0 ]
    ! incus network acl create oidc-openfga:test-acl || false
    incus network acl delete acl1

    # Should not be able to see or create network zones.
    incus network zone create zone1
    [ "$(incus network zone list oidc-openfga: -f csv | wc -l)" = 0 ]
    ! incus network zone create oidc-openfga:test-zone || false
    incus network zone delete zone1

    # Should not be able to see or create profiles.
    [ "$(incus profile list oidc-openfga: -f csv | wc -l)" = 0 ]
    ! incus profile create oidc-openfga:test-profile || false

    # Should not be able to see or create image aliases
    test_image_fingerprint="$(incus image info testimage | awk '/^Fingerprint/ {print $2}')"
    [ "$(incus image alias list oidc-openfga: -f csv | wc -l)" = 0 ]
    ! incus image alias create oidc-openfga:testimage2 "${test_image_fingerprint}" || false

    # Should not be able to see or create storage pool volumes.
    pool_name="$(incus storage list oidc-openfga: -f csv | cut -d, -f1)"
    incus storage volume create "${pool_name}" vol1
    [ "$(incus storage volume list "oidc-openfga:${pool_name}" -f csv | wc -l)" = 0 ]
    [ "$(incus storage volume list "oidc-openfga:${pool_name}" --all-projects -f csv | wc -l)" = 0 ]
    ! incus storage volume create "oidc-openfga:${pool_name}" test-volume || false
    incus storage volume delete "${pool_name}" vol1

    # Should not be able to see any operations.
    [ "$(incus operation list oidc-openfga: -f csv | wc -l)" = 0 ]
    [ "$(incus operation list oidc-openfga: --all-projects -f csv | wc -l)" = 0 ]

    # Image list will still work but none will be shown because none are public.
    [ "$(incus image list oidc-openfga: -f csv | wc -l)" = 0 ]

    # Image edit will fail. Note that this fails with "not found" because we fail to resolve the alias (image is not public
    # so it is not returned from the DB).
    ! incus image set-property oidc-openfga:testimage requirements.secureboot true || false
    test_image_fingerprint_short="$(echo "${test_image_fingerprint}" | cut -c1-12)"
    ! incus image set-property "oidc-openfga:${test_image_fingerprint_short}" requirements.secureboot true || false

    # Should be able to list public images.
    incus image show testimage | sed -e "s/public: false/public: true/" | incus image edit testimage
    incus image list oidc-openfga: -f csv | grep -Fq "${test_image_fingerprint_short}"
    incus image show testimage | sed -e "s/public: true/public: false/" | incus image edit testimage
}

user_is_instance_user() {
    instance_name="${1}"

    # Check we can still interact with the instance.
    touch "${TEST_DIR}/tmp"
    incus file push "${TEST_DIR}/tmp" "oidc-openfga:${instance_name}/root/tmpfile.txt"
    INC_LOCAL='' incus_remote exec "oidc-openfga:${instance_name}" -- rm /root/tmpfile.txt
    rm "${TEST_DIR}/tmp"

    # We can't edit the instance though
    ! incus config set "oidc-openfga:${instance_name}" user.fizz=buzz || false
}
