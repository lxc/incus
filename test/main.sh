#!/bin/sh -eu
[ -n "${GOPATH:-}" ] && export "PATH=${GOPATH}/bin:${PATH}"

# Don't translate incus output for parsing in it in tests.
export LC_ALL="C"

# Force UTC for consistency
export TZ="UTC"

export DEBUG=""
if [ -n "${INCUS_VERBOSE:-}" ]; then
    DEBUG="--verbose"
fi

if [ -n "${INCUS_DEBUG:-}" ]; then
    DEBUG="--debug"
fi

if [ -n "${DEBUG:-}" ]; then
    set -x
fi

if [ -z "${INCUS_BACKEND:-}" ]; then
    INCUS_BACKEND="dir"
fi

# shellcheck disable=SC2034
INCUS_NETNS=""

import_subdir_files() {
    test "$1"
    # shellcheck disable=SC2039,3043
    local file
    for file in "$1"/*.sh; do
        # shellcheck disable=SC1090
        . "$file"
    done
}

import_subdir_files includes

echo "==> Checking for dependencies"
check_dependencies incusd incus curl dnsmasq jq git xgettext sqlite3 msgmerge msgfmt shuf setfacl socat dig

if [ "${USER:-'root'}" != "root" ]; then
    echo "The testsuite must be run as root." >&2
    exit 1
fi

if [ -n "${INCUS_LOGS:-}" ] && [ ! -d "${INCUS_LOGS}" ]; then
    echo "Your INCUS_LOGS path doesn't exist: ${INCUS_LOGS}"
    exit 1
fi

echo "==> Available storage backends: $(available_storage_backends | sort)"
if [ "$INCUS_BACKEND" != "random" ] && ! storage_backend_available "$INCUS_BACKEND"; then
    if [ "${INCUS_BACKEND}" = "ceph" ] && [ -z "${INCUS_CEPH_CLUSTER:-}" ]; then
        echo "Ceph storage backend requires that \"INCUS_CEPH_CLUSTER\" be set."
        exit 1
    elif [ "${INCUS_BACKEND}" = "linstor" ] && [ -z "${INCUS_LINSTOR_CLUSTER:-}" ]; then
        echo "LINSTOR storage backend requires that \"INCUS_LINSTOR_CLUSTER\" be set."
        exit 1
    elif [ "${INCUS_BACKEND}" = "truenas" ] && [ -z "${INCUS_TRUENAS_DATASET:-}" ]; then
        echo "TrueNAS storage backend requires that \"INCUS_TRUENAS_DATASET\" be set."
        exit 1
    fi
    echo "Storage backend \"$INCUS_BACKEND\" is not available"
    exit 1
fi
echo "==> Using storage backend ${INCUS_BACKEND}"

import_storage_backends

if [ "${INCUS_BACKEND}" = "truenas" ] && { [ "$#" -eq 0 ] || [ "$1" = "all" ] || [ "$1" = "cluster" ]; }; then
    # The cluster tests use net-ns which is incompatible with open-iscsi
    echo "TrueNAS storage backend does not support the cluster tests. Please specify a list of test suites, or 'standalone'"
    exit 1
fi

cleanup() {
    # Allow for failures and stop tracing everything
    set +ex
    DEBUG=

    # Allow for inspection
    if [ -n "${INCUS_INSPECT:-}" ]; then
        if [ "${TEST_RESULT}" != "success" ]; then
            echo "==> TEST DONE: ${TEST_CURRENT_DESCRIPTION}"
        fi
        echo "==> Test result: ${TEST_RESULT}"

        # shellcheck disable=SC2086
        printf "To poke around, use:\\n INCUS_DIR=%s INCUS_CONF=%s sudo -E %s/bin/incus COMMAND\\n" "${INCUS_DIR}" "${INCUS_CONF}" ${GOPATH:-}
        echo "Tests Completed (${TEST_RESULT}): hit enter to continue"
        read -r _
    fi

    echo ""
    echo "df -h output:"
    df -h

    if [ "${TEST_RESULT}" != "success" ]; then
        # dmesg may contain oops, IO errors, crashes, etc
        echo "::group::dmesg logs"
        journalctl --quiet --no-hostname --no-pager --boot=0 --lines=100 --dmesg
        echo "::endgroup::"
    fi

    if [ -n "${GITHUB_ACTIONS:-}" ]; then
        echo "==> Skipping cleanup (GitHub Action runner detected)"
    else
        echo "==> Cleaning up"

        umount -l "${TEST_DIR}/dev"
        shutdown_openfga
        cleanup_incus "$TEST_DIR"
    fi

    echo ""
    echo ""
    if [ "${TEST_RESULT}" != "success" ]; then
        echo "==> TEST DONE: ${TEST_CURRENT_DESCRIPTION}"
    fi
    echo "==> Test result: ${TEST_RESULT}"
}

# Must be set before cleanup()
TEST_CURRENT=setup
TEST_CURRENT_DESCRIPTION=setup
# shellcheck disable=SC2034
TEST_RESULT=failure

trap cleanup EXIT HUP INT TERM

# Import all the testsuites
import_subdir_files suites

# Setup test directory
TEST_DIR=$(mktemp -d -p "$(pwd)" tmp.XXX)
chmod +x "${TEST_DIR}"

if [ -n "${INCUS_TMPFS:-}" ]; then
    mount -t tmpfs tmpfs "${TEST_DIR}" -o mode=0751 -o size=6G
fi

mkdir -p "${TEST_DIR}/dev"
mount -t tmpfs none "${TEST_DIR}"/dev
export INCUS_DEVMONITOR_DIR="${TEST_DIR}/dev"

INCUS_CONF=$(mktemp -d -p "${TEST_DIR}" XXX)
export INCUS_CONF

INCUS_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
export INCUS_DIR
chmod +x "${INCUS_DIR}"
spawn_incus "${INCUS_DIR}" true
INCUS_ADDR=$(cat "${INCUS_DIR}/incus.addr")
export INCUS_ADDR

run_test() {
    TEST_CURRENT=${1}
    TEST_CURRENT_DESCRIPTION=${2:-${1}}
    TEST_UNMET_REQUIREMENT=""

    echo "==> TEST BEGIN: ${TEST_CURRENT_DESCRIPTION}"
    START_TIME=$(date +%s)

    # shellcheck disable=SC2039,3043
    local skip=false

    # Skip test if requested.
    if [ -n "${INCUS_SKIP_TESTS:-}" ]; then
        for testName in ${INCUS_SKIP_TESTS}; do
            if [ "test_${testName}" = "${TEST_CURRENT}" ]; then
                echo "==> SKIP: ${TEST_CURRENT} as specified in INCUS_SKIP_TESTS"
                skip=true
                break
            fi
        done
    fi

    if [ "${skip}" = false ]; then
        # Run test.
        ${TEST_CURRENT}

        # Check whether test was skipped due to unmet requirements, and if so check if the test is required and fail.
        if [ -n "${TEST_UNMET_REQUIREMENT}" ]; then
            if [ -n "${INCUS_REQUIRED_TESTS:-}" ]; then
                for testName in ${INCUS_REQUIRED_TESTS}; do
                    if [ "test_${testName}" = "${TEST_CURRENT}" ]; then
                        echo "==> REQUIRED: ${TEST_CURRENT} ${TEST_UNMET_REQUIREMENT}"
                        false
                        return
                    fi
                done
            else
                # Skip test if its requirements are not met and is not specified in required tests.
                echo "==> SKIP: ${TEST_CURRENT} ${TEST_UNMET_REQUIREMENT}"
            fi
        fi
    fi

    END_TIME=$(date +%s)

    echo "==> TEST DONE: ${TEST_CURRENT_DESCRIPTION} ($((END_TIME - START_TIME))s)"
}

# Essential features that make Incus work
run_standalone_core() {
    run_test test_certificate_edit "Certificate edit"
    run_test test_config_profiles "profiles and configuration"
    run_test test_config_device_names "device names"
    run_test test_database_no_disk_space "database out of disk space"
    run_test test_database_restore "database restore"
    run_test test_filtering "API filtering"
    run_test test_fuidshift "fuidshift"
    run_test test_get_operations "test_get_operations"
    run_test test_operation_wait "operation wait without events"
    run_test test_image_acl "image acl"
    run_test test_image_auto_update "image auto-update"
    run_test test_image_expiry "image expiry"
    run_test test_image_import_dir "import image from directory"
    run_test test_image_import_alias_description "import image with alias descriptions"
    run_test test_image_import_with_reuse "import image with reuse flag"
    run_test test_image_list_all_aliases "image list all aliases"
    run_test test_image_prefer_cached "image prefer cached"
    run_test test_image_refresh "image refresh"
    run_test test_image_split "image split"
    run_test test_incus_user "incus-user"
    run_test test_init_auto "incus admin init auto"
    run_test test_init_interactive "incus admin init interactive"
    run_test test_init_preseed "incus admin init preseed"
    run_test test_init_dump "incus admin init dump"
    run_test test_kernel_limits "kernel limits"
    run_test test_metrics "Metrics"
    run_test test_pki "PKI mode"
    run_test test_profiles_project_default "profiles in default project"
    run_test test_profiles_project_images "profiles in project with images enabled and profiles disabled"
    run_test test_profiles_project_images_profiles "profiles in project with images and profiles enabled"
    run_test test_profiles_project_profiles "profiles in project with images disabled and profiles enabled"
    run_test test_projects_backups "backups inside projects"
    run_test test_projects_boot_order "boot order inside projects"
    run_test test_projects_containers "containers inside projects"
    run_test test_projects_crud "projects CRUD operations"
    run_test test_projects_default "default project"
    run_test test_projects_images_default "images from the global default project"
    run_test test_projects_images "images inside projects"
    run_test test_projects_limits "projects limits"
    run_test test_projects_network "projects and networks"
    run_test test_projects_profiles_default "profiles from the global default project"
    run_test test_projects_profiles "profiles inside projects"
    run_test test_projects_restrictions "projects restrictions"
    run_test test_projects_snapshots "snapshots inside projects"
    run_test test_projects_usage "projects usage"
    run_test test_query "query"
    run_test test_resources "resources"
    run_test test_security_protection "container protection"
    run_test test_security "security features"
    run_test test_server_config "server configuration"
    run_test test_sql "SQL"
    run_test test_systemd "systemd"
    run_test test_template "file templating"
    run_test test_tls_jwt "JWT authentication"
    run_test test_tls_restrictions "TLS restrictions"
    run_test test_warnings "Warnings"
    run_test test_warnings_forced_stop "Warnings on forced stops"
}

# Tests related to storage and storage drivers (will be run on all drivers).
run_standalone_storage() {
    run_test test_backup_different_instance_uuid "backup instance and check instance UUIDs"
    run_test test_backup_export "backup export"
    run_test test_backup_export_import_instance_only "backup export and import instance only"
    run_test test_backup_export_import_recover "backup export, import, and recovery"
    run_test test_backup_import "backup import"
    run_test test_backup_rename "backup rename"
    run_test test_backup_volume_expiry "backup volume expiry"
    run_test test_backup_volume_export "backup volume export"
    run_test test_backup_volume_rename_delete "backup volume rename and delete"
    run_test test_bucket_recover "bucket recover"
    run_test test_container_devices_disk "container devices - disk"
    run_test test_container_local_cross_pool_handling "container local cross pool handling"
    run_test test_container_move "container server-side move"
    run_test test_dependent_volumes "dependent volumes"
    run_test test_incremental_copy "incremental container copy"
    run_test test_migration "migration"
    run_test test_projects_storage "projects and storage pools"
    run_test test_snap_expiry "snapshot expiry"
    run_test test_snap_restore "snapshot restores"
    run_test test_snap_schedule "snapshot scheduling"
    run_test test_snapshots "container snapshots"
    run_test test_snap_volume_db_recovery "snapshot volume database record recovery"
    run_test test_storage_bucket_export "storage buckets export and import"
    run_test test_storage_buckets "storage buckets"
    run_test test_storage_buckets_drivers "storage buckets on all local drivers"
    run_test test_storage_driver_btrfs "btrfs storage driver"
    run_test test_storage_driver_ceph "ceph storage driver"
    run_test test_storage_driver_ceph_librbd "ceph storage driver (librbd)"
    run_test test_storage_driver_cephfs "cephfs storage driver"
    run_test test_storage_driver_linstor "linstor storage driver"
    run_test test_storage_driver_truenas "truenas storage driver"
    run_test test_storage_driver_zfs "zfs storage driver"
    run_test test_storage_local_volume_handling "storage local volume handling"
    run_test test_storage_profiles "storage profiles"
    run_test test_storage "storage"
    run_test test_storage_volume_attach "attaching storage volumes"
    run_test test_storage_volume_filemanip "storage volume file manipulations"
    run_test test_storage_volume_import "storage volume import"
    run_test test_storage_volume_initial_config "storage volume initial configuration"
    run_test test_storage_volume_rebuild "storage volume rebuild"
    run_test test_storage_volume_recover "Recover storage volumes"
    run_test test_storage_volume_snapshots "storage volume snapshots"
}

# Tests related to virtual machines (needs QEMU and KVM)
run_standalone_vm() {
    run_test test_cloud_init_vm "VM cloud-init"
    run_test test_cpu_vm "VM CPU hotplug"
    run_test test_guestapi_vm "VM guest API"
    run_test test_network_routed "VM routed NIC"
    run_test test_nvram_vm "VM NVRAM"
    run_test test_storage_disks_vm "VM disk devices"
    run_test test_storage_vm "VM storage"
    run_test test_storage_volumes_vm "VM storage volumes"
}

# Network and networking related tests
run_standalone_network() {
    run_test test_address_set "network address set"
    run_test test_container_devices_nic_bridged_acl "container devices - nic - bridged - acl"
    run_test test_container_devices_nic_bridged "container devices - nic - bridged"
    run_test test_container_devices_nic_bridged_filtering "container devices - nic - bridged - filtering"
    run_test test_container_devices_nic_bridged_vlan "container devices - nic - bridged - vlan"
    run_test test_container_devices_nic_ipvlan "container devices - nic - ipvlan"
    run_test test_container_devices_nic_macvlan "container devices - nic - macvlan"
    run_test test_container_devices_nic_p2p "container devices - nic - p2p"
    run_test test_container_devices_nic_physical "container devices - nic - physical"
    run_test test_container_devices_nic_routed "container devices - nic - routed"
    run_test test_container_devices_nic_routed_acl "container devices - nic - routed - acl"
    run_test test_container_devices_nic_sriov "container devices - nic - sriov"
    run_test test_container_devices_proxy "container devices - proxy"
    run_test test_network_acl "network ACL management"
    run_test test_network_bridge_firewall "network bridge firewall"
    run_test test_network_dhcp_routes "network dhcp routes"
    run_test test_network_forward "network address forwards"
    run_test test_network_hwaddr_pattern "network MAC address pattern"
    run_test test_network_evpn "network vtep and evpn"
    run_test test_network "network management"
    run_test test_network_ovn_acl "OVN network ACLs"
    run_test test_network_ovn_basic "OVN network basics"
    run_test test_network_ovn_cluster_retry "OVN network creation retry in a cluster"
    run_test test_network_ovn_dhcp_reservation "OVN network DHCP reservations"
    run_test test_network_ovn_forward "OVN network address forwards"
    run_test test_network_ovn_l3only "OVN network layer 3 only mode"
    run_test test_network_ovn_load_balancer "OVN network load balancers"
    run_test test_network_ovn_nested_vlan "OVN network nested VLANs"
    run_test test_network_ovn_parent "OVN network parent"
    run_test test_network_ovn_parent_snat "OVN network parent SNAT handling"
    run_test test_network_ovn_peering "OVN network peering"
    run_test test_network_peers "network peers"
    run_test test_network_zone "network DNS zones"
    run_test test_oidc "OpenID Connect"
    run_test test_openfga "OpenFGA"
    run_test test_authorization_scriptlet "authorization scriptlet"
    run_test test_remote_admin "remote administration"
    run_test test_remote_generate_certificate "remote certificate generation"
    run_test test_remote_agent "remote SSH agent keys"
    run_test test_remote_url "remote url handling"
    run_test test_remote_url_with_token "remote url handling with tokens"
    run_test test_remote_usage "remote usage"
    run_test test_remote_keepalive "remote keepalive proxy"
    run_test test_list_all_remotes "list all remotes"
    run_test test_syslog_socket "Syslog socket"
}

# Any other container test
run_standalone_container() {
    run_test test_basic_usage "basic usage"
    run_test test_cgroup "cgroup limits"
    run_test test_cloud_init "cloud-init"
    run_test test_concurrent "concurrent startup"
    run_test test_concurrent_exec "concurrent exec"
    run_test test_config_edit "container configuration edit"
    run_test test_config_edit_container_snapshot_pool_config "container and snapshot volume configuration edit"
    run_test test_console "console"
    run_test test_container_bpf_token "BPF token delegation"
    run_test test_container_devices_disk_restricted "container devices - disk - restricted"
    run_test test_container_devices_gpu "container devices - gpu"
    run_test test_container_devices_infiniband_physical "container devices - infiniband - physical"
    run_test test_container_devices_infiniband_sriov "container devices - infiniband - sriov"
    run_test test_container_devices_tpm "container devices - tpm"
    run_test test_container_devices_unix_block "container devices - unix-block"
    run_test test_container_devices_unix_char "container devices - unix-char"
    run_test test_container_metadata "manage container metadata and templates"
    run_test test_container_oci "OCI containers"
    run_test test_container_recover "container recover"
    run_test test_container_snapshot_config "container snapshot configuration"
    run_test test_container_syscall_interception "container syscall interception"
    run_test test_dev_incus "/dev/incus"
    run_test test_exec "exec"
    run_test test_exec_exit_code "exec exit code"
    run_test test_fdleak "fd leak"
    run_test test_filemanip "file manipulations"
    run_test test_idmap "id mapping"
    run_test test_interception "syscall interception"
    run_test test_lxc_to_incus "LXC to Incus"
    run_test test_port_forward "port forward"
    run_test test_property "container property"
}

# Regression tests for publicly disclosed security advisories.
run_standalone_security() {
    run_test test_security_regression_config_injection "security advisories - config and value injection"
    run_test test_security_regression_restricted_project "security advisories - restricted project enforcement"
    run_test test_security_regression_backup_import "security advisories - backup and volume import"
    run_test test_security_regression_backup_dos "security advisories - backup and volume import DoS"
    run_test test_security_regression_bucket_dos "security advisories - bucket import DoS"
    run_test test_security_regression_image_symlink "security advisories - image symlink traversal"
    run_test test_security_regression_template_traversal "security advisories - template path traversal"
    run_test test_security_regression_vm_template_traversal "security advisories - VM template path traversal"
    run_test test_security_regression_vm_screenshot_symlink "security advisories - VM screenshot symlink"
    run_test test_security_regression_vm_smbios_key "security advisories - VM SMBIOS key injection"
    run_test test_security_regression_nbd_socket "security advisories - NBD disk export socket"
    run_test test_security_regression_ovn_tls_ca "security advisories - OVN TLS CA verification"
    run_test test_security_regression_cluster_migration_override "security advisories - cluster migration override"
    run_test test_security_regression_cluster_refresh_pull "security advisories - cluster refresh pull migration"
    run_test test_security_regression_bucket_security "security advisories - storage bucket security"
    run_test test_security_regression_systemd_credential "security advisories - systemd credential traversal"
    run_test test_security_regression_rebuild_idmap "security advisories - rebuild idmap allocation"
    run_test test_security_regression_operation_cancel "security advisories - operation cancellation access"
    run_test test_security_regression_operation_secret "security advisories - operation websocket secrets"
    run_test test_security_regression_guestapi_image "security advisories - guest API image export project"
    run_test test_security_regression_guestapi_cgroup "security advisories - guest API cgroup identity"
    run_test test_security_regression_networkacl_events "security advisories - network ACL event privilege"
    run_test test_security_regression_s3_signed_payload "security advisories - S3 signed payload buffering DoS"
    run_test test_security_regression_copy_privileged "security advisories - cross-project copy restriction"
    run_test test_security_regression_snapshot_restore_privileged "security advisories - snapshot restore restriction"
    run_test test_security_regression_import_body_limit "security advisories - request body size limit"
    run_test test_security_regression_cert_chain "security advisories - client certificate chain"
    run_test test_security_regression_image_fingerprint "security advisories - image fingerprint validation"
    run_test test_security_regression_image_cross_project "security advisories - cross-project image reuse"
    run_test test_security_regression_image_url_ssrf "security advisories - image URL import SSRF"
    run_test test_security_regression_image_url_hash "security advisories - image URL hash traversal"
    run_test test_security_regression_metadata_symlink "security advisories - instance metadata symlink"
    run_test test_security_regression_backup_nil_container "security advisories - backup nil container"
    run_test test_security_regression_image_export_traversal "security advisories - image export path traversal"
    run_test test_security_regression_bridge_antispoof "security advisories - bridge antispoofing rule order"
    run_test test_security_regression_bridge_dhcp_order "security advisories - bridge DHCP rule order"
    run_test test_security_regression_webui_token "security advisories - webui token validation"
    run_test test_security_regression_simplestreams_fingerprint "security advisories - simplestreams combined fingerprint"
    run_test test_security_regression_project_isolation "security advisories - project isolation"
    run_test test_security_regression_storage_pool_perms "security advisories - storage pool permissions"
    run_test test_security_regression_cert_metadata "security advisories - certificate metadata and inherited listings"
    run_test test_security_regression_backup_dependent_volume "security advisories - backup import dependent volumes"
    run_test test_security_regression_live_migration_secret "security advisories - live migration state secret"
    run_test test_security_regression_large_request_bodies "security advisories - large request body limits"
    run_test test_security_regression_push_migration "security advisories - push mode migration restriction"
    run_test test_security_regression_qemu_config_value "security advisories - QEMU config value escaping"
    run_test test_security_regression_instance_volume_config "security advisories - instance volume config restriction"
    run_test test_security_regression_migration_message_size "security advisories - migration message size bound"
    run_test test_security_regression_tpm_device_numbers "security advisories - TPM device numbers"
    run_test test_security_regression_bridged_nic_routes "security advisories - bridged NIC route restriction"
    run_test test_security_regression_volume_snapshot_names "security advisories - migrated volume snapshot names"
    run_test test_security_regression_metrics_labels "security advisories - metrics label escaping"
    run_test test_security_regression_restricted_snapshots "security advisories - snapshot restriction on copy, migration and import"
    run_test test_security_regression_block_file_symlink "security advisories - symlinked VM block file"
    run_test test_security_regression_device_cgroup "security advisories - devices cgroup for unprivileged containers"
    run_test test_security_regression_cert_project_rewrite "security advisories - cert project rewrite"
    run_test test_security_regression_cert_deleted_project "security advisories - cert deleted project"
    run_test test_security_regression_oidc_token_binding "security advisories - oidc token binding"
    run_test test_security_regression_volume_content_type "security advisories - volume content type"
    run_test test_security_regression_split_image_rootfs "security advisories - split image rootfs"
    run_test test_security_regression_device_paths "security advisories - device paths"
    run_test test_security_regression_restricted_idmap_root "security advisories - restricted idmap root"
    run_test test_security_regression_vm_image_backing_file "security advisories - vm image backing file"
    run_test test_security_regression_liblxc_config_file "security advisories - liblxc config file"
    run_test test_security_regression_syscall_lists "security advisories - syscall lists"
    run_test test_security_regression_volatile_hwaddr "security advisories - volatile hwaddr"
    run_test test_security_regression_instance_dir_owner "security advisories - instance dir owner"
    run_test test_security_regression_proxy_socket_paths "security advisories - proxy socket paths"
    run_test test_security_regression_file_api_nss "security advisories - file api nss"
    run_test test_security_regression_hotplug_readonly_shifted "security advisories - hotplug readonly shifted"
    run_test test_security_regression_mount_fuse_descriptors "security advisories - mount fuse descriptors"
    run_test test_security_regression_restricted_selinux_context "security advisories - restricted selinux context"
    run_test test_security_regression_restricted_cpu_allowance "security advisories - restricted cpu allowance"
    run_test test_security_regression_import_root_pool_override "security advisories - import root pool override"
    run_test test_security_regression_restricted_snapshot_config "security advisories - restricted snapshot config"
    run_test test_security_regression_restricted_stateful_containers "security advisories - restricted stateful containers"
    run_test test_security_regression_backup_record_scope "security advisories - backup record scope"
    run_test test_security_regression_dependent_disk_project "security advisories - dependent disk project"
    run_test test_security_regression_restore_foreign_snapshot "security advisories - restore foreign snapshot"
    run_test test_security_regression_image_tokens "security advisories - image tokens"
    run_test test_security_regression_image_token_scope "security advisories - image token scope"
    run_test test_security_regression_image_token_limit "security advisories - image token limit"
    run_test test_security_regression_image_upload_replace "security advisories - image upload replace"
    run_test test_security_regression_export_pool_config "security advisories - export pool config"
    run_test test_security_regression_exec_environment "security advisories - exec environment"
    run_test test_security_regression_bucket_key_names "security advisories - bucket key names"
    run_test test_security_regression_nic_host_name "security advisories - nic host name"
    run_test test_security_regression_acl_parent_nic "security advisories - acl parent nic"
    run_test test_security_regression_zone_file_lines "security advisories - zone file lines"
    run_test test_security_regression_project_limits "security advisories - project limits"
    run_test test_security_regression_project_limits_zero_size "security advisories - project limits zero size"
    run_test test_security_regression_project_limits_pool "security advisories - project limits pool"
    run_test test_security_regression_profile_update_validation "security advisories - profile update validation"
    run_test test_security_regression_network_allocations "security advisories - network allocations"
    run_test test_security_regression_filter_regexp "security advisories - filter regexp"
    run_test test_security_regression_template_without_definition "security advisories - template without definition"
    run_test test_security_regression_image_without_properties "security advisories - image without properties"
    run_test test_security_regression_config_expansion "security advisories - config expansion"
    run_test test_security_regression_unreadable_dates "security advisories - unreadable dates"
    run_test test_security_regression_restricted_targets "security advisories - restricted targets"
    run_test test_security_regression_guestapi_body_size "security advisories - guestapi body size"
    run_test test_security_regression_netns_address_count "security advisories - netns address count"
    run_test test_security_regression_image_server_replies "security advisories - image server replies"
    run_test test_security_regression_proxy_apparmor_paths "security fixes - proxy apparmor paths"
    run_test test_security_regression_volume_sftp_nbd_type "security fixes - volume sftp nbd type"
    run_test test_security_regression_volume_refresh_migration_type "security fixes - volume refresh migration type"
    run_test test_security_regression_bucket_backup_export_traversal "security fixes - bucket backup export traversal"
    run_test test_security_regression_volume_initial_mode "security fixes - volume initial mode"
    run_test test_security_regression_disk_ceph_source "security fixes - disk ceph source"
    run_test test_security_regression_cluster_forwarded_headers "security fixes - cluster forwarded headers"
    run_test test_security_regression_cluster_move_volatile_override "security fixes - cluster move volatile override"
    run_test test_security_regression_cluster_move_pool_override "security fixes - cluster move pool override"
    run_test test_security_regression_cluster_server_cert_name "security fixes - cluster server cert name"
    run_test test_security_regression_pki_metrics_certificate "security fixes - pki metrics certificate"
    run_test test_security_regression_pki_restricted_rekey "security fixes - pki restricted rekey"
    run_test test_security_regression_pki_ca_fingerprint "security fixes - pki ca fingerprint"
    run_test test_security_regression_vm_disk_format_startup "security fixes - vm disk format at startup"
    run_test test_security_regression_mac_filter_ingress "security fixes - mac filtering at device ingress"
    run_test test_security_regression_zfs_import_mountpoint "security fixes - optimized zfs import mount point"
    run_test test_security_regression_bucket_inherited_keys "security fixes - inherited bucket S3 keys"
    run_test test_security_regression_template_device_node "security fixes - template file device node"
    run_test test_security_regression_oidc_empty_subject "security fixes - oidc empty subject"
    run_test test_security_regression_image_remote_fingerprint "security fixes - image remote fingerprint"
    run_test test_security_regression_migration_volume_config "security fixes - migration volume config"
    run_test test_security_regression_image_delta_base "security fixes - image delta base"
    run_test test_security_regression_disk_staging_nosuid "security fixes - disk staging nosuid"
    run_test test_security_regression_vm_publish_disk_format "security fixes - vm publish disk format"
    run_test test_security_regression_vm_virtiofsd_restricted "security fixes - vm virtiofsd restricted"
    run_test test_security_regression_exec_output_symlink "security fixes - exec output symlink"
    run_test test_security_regression_volume_file_type "security fixes - volume file type"
    run_test test_security_regression_daemon_volume "security fixes - daemon volume"
    run_test test_security_regression_restricted_live_migration "security fixes - restricted live migration"
    run_test test_security_regression_macvlan_network_vlan "security fixes - macvlan network vlan"
    run_test test_security_regression_vlan_long_parent "security fixes - vlan long parent"
    run_test test_security_regression_server_config_secrets "security fixes - server config secrets"
    run_test test_security_regression_refresh_needs_edit "security fixes - refresh needs edit"
    run_test test_security_regression_image_view_on_create "security fixes - image view on create"
    run_test test_security_regression_view_no_data "security fixes - view gives no data"
    run_test test_security_regression_attach_needs_view "security fixes - attach needs view"
    run_test test_security_regression_snapshot_migration_needs_edit "security fixes - snapshot migration needs edit"
    run_test test_security_regression_image_copy_rewrite "security fixes - image copy rewrite"
    run_test test_security_regression_physical_nic_swap "security fixes - physical nic swap"
    run_test test_security_regression_network_zone_restricted "security fixes - network zone restricted"
    run_test test_security_regression_cluster_member_storage "security fixes - cluster member storage"
    run_test test_security_regression_bucket_backup_names "security fixes - bucket backup names"
    run_test test_security_regression_short_lease "security fixes - short lease"
    run_test test_security_regression_instance_without_config "security fixes - instance without config"
    run_test test_security_regression_image_null_template "security fixes - image null template"
    run_test test_security_regression_backup_no_expanded_config "security fixes - backup no expanded config"
    run_test test_security_regression_bridge_unwanted_frames "security fixes - bridge unwanted frames"
    run_test test_security_regression_image_disk_limit "security fixes - image disk limit"
    run_test test_security_regression_file_path_form "security fixes - file path form"
    run_test test_security_regression_backup_block_size "security fixes - backup block size"
    run_test test_security_regression_vm_image_content_size "security fixes - vm image content size"
    run_test test_security_regression_nvram_null_data "security fixes - nvram null data"
    run_test test_security_regression_nvram_file_name "security fixes - nvram file name"
    run_test test_security_regression_dhcp_chaddr_filter "security fixes - dhcp chaddr filter"
    run_test test_security_regression_dhcp_client_names "security fixes - dhcp client names"
    run_test test_security_regression_neighbor_subnet "security fixes - neighbor subnet"
    run_test test_security_regression_refresh_private_reuse "security fixes - refresh private reuse"
    run_test test_security_regression_download_content_hash "security fixes - download content hash"
    run_test test_security_regression_autoupdate_other_project "security fixes - autoupdate other project"
    run_test test_security_regression_refresh_disk_limit "security fixes - refresh disk limit"
    run_test test_security_regression_cluster_image_reuse "security fixes - cluster image reuse"
    run_test test_security_regression_cluster_image_server_order "security fixes - cluster image server order"
    run_test test_security_regression_stored_backup_budget "security fixes - stored backup budget"
    run_test test_security_regression_image_redirects "security fixes - image redirects"
    run_test test_security_regression_vlan_list_expansion "security fixes - vlan list expansion"
    run_test test_security_regression_acl_used_by "security fixes - acl used by"
    run_test test_security_regression_networks_all_projects "security fixes - networks all projects"
    run_test test_security_regression_bucket_backups_removed "security fixes - bucket backups removed"
    run_test test_security_regression_volume_snapshot_index "security fixes - volume snapshot index"
    run_test test_security_regression_nic_conflict_stopped "security fixes - nic conflict stopped"
    run_test test_security_regression_exec_unused_streams "security fixes - exec unused streams"
    run_test test_security_regression_acl_shared_network "security fixes - acl shared network"
    run_test test_security_regression_file_listing_size "security fixes - file listing size"
    run_test test_security_regression_backup_target_response "security fixes - backup target response"
    run_test test_security_regression_split_publish_memory "security fixes - split publish memory"
    run_test test_security_regression_xz_dictionary "security fixes - xz dictionary"
    run_test test_security_regression_profile_update_error "security fixes - profile update error"
    run_test test_security_regression_integration_used_by "security fixes - integration used by"
    run_test test_security_regression_cluster_propagation "security fixes - cluster propagation"
    run_test test_security_regression_template_hardening "security fixes - template hardening"
    run_test test_security_regression_template_output_limit "security fixes - template output limit"
    run_test test_security_regression_snapshot_schedule_validation "security fixes - snapshot schedule validation"
    run_test test_security_regression_network_create_lock "security fixes - network create lock"
    run_test test_security_regression_instance_file_sizes "security fixes - instance file sizes"
    run_test test_security_regression_dhcp_pid_file "security fixes - dhcp pid file"
    run_test test_security_regression_security_tags "security fixes - security tags"
    run_test test_security_regression_server_events "security fixes - server events"
    run_test test_security_regression_sftp_idle_snapshot "security fixes - sftp idle snapshot"
    run_test test_security_regression_os_release_size "security fixes - os release size"
    run_test test_security_regression_hardlink_map "security fixes - hardlink map"
    run_test test_security_regression_volume_migration_control "security fixes - volume migration control"
    run_test test_security_regression_client_event_size "security fixes - client event size"
    run_test test_security_regression_bitmap_names "security fixes - bitmap names"
    run_test test_security_regression_fsmonitor_limits "security fixes - fsmonitor limits"
    run_test test_security_regression_vsock_ports "security fixes - vsock ports"
    run_test test_security_regression_accept_emfile "security fixes - accept emfile"
    run_test test_security_regression_autostart_hooks "security fixes - autostart hooks"
    run_test test_security_regression_cluster_token_expiry "security fixes - cluster token expiry"
    run_test test_security_regression_cluster_pki_crl "security fixes - cluster pki crl"
    run_test test_security_regression_events_lost_trust "security fixes - events lost trust"
    run_test test_security_regression_oidc_id_token "security fixes - oidc id token"
    run_test test_security_regression_port_forward_address "security fixes - port forward address"
    run_test test_security_regression_image_export_alias "security fixes - image export alias"
    run_test test_security_regression_backup_decompression_budget "security fixes - backup decompression budget"
    run_test test_security_regression_nbd_default_listener "security fixes - nbd default listener"
    run_test test_security_regression_webui_browser_args "security fixes - webui browser args"
    run_test test_security_regression_backup_snapshot_name "security fixes - backup snapshot name"
    run_test test_security_regression_console_log_entitlement "security fixes - console log entitlement"
    run_test test_security_regression_image_upload_alias "security fixes - image upload alias"
    run_test test_security_regression_crl_after_cert_update "security fixes - crl after cert update"
    run_test test_security_regression_cert_update_stale_record "security fixes - cert update stale record"
    run_test test_security_regression_proxy_udp_sessions "security fixes - proxy udp sessions"
    run_test test_security_regression_port_forward_timeout "security fixes - port forward timeout"
    run_test test_security_regression_apparmor_profile_leftover "security fixes - apparmor profile leftover"
    run_test test_security_regression_image_pull_budget "security fixes - image pull budget"
    run_test test_security_regression_image_pull_lock "security fixes - image pull lock"
    run_test test_security_regression_oidc_unverified_email "security fixes - oidc unverified email"
    run_test test_security_regression_startup_gate "security fixes - startup gate"
    run_test test_security_regression_rename_lock "security fixes - rename lock"
    run_test test_security_regression_oci_fingerprint "security fixes - oci fingerprint"
    run_test test_security_regression_cpu_balance_invalid_set "security fixes - cpu balance invalid set"
    run_test test_security_regression_profile_filter_tx "security fixes - profile filter tx"
    run_test test_security_regression_publish_lock "security fixes - publish lock"
    run_test test_security_regression_forkfile_closed_listener "security fixes - forkfile closed listener"
    run_test test_security_regression_mountinfo_escape "security fixes - mountinfo escape"
    run_test test_security_regression_agent_tcp_probe "security fixes - agent tcp probe"
    run_test test_security_regression_oci_unpacked_budget "security fixes - oci unpacked budget"
    run_test test_security_regression_oci_staged_budget "security fixes - oci staged budget"
    run_test test_security_regression_dependent_volume_config "security fixes - dependent volume config"
    run_test test_security_regression_pinned_server_cert "security fixes - pinned server certificate"
    run_test test_security_regression_remote_token_fingerprint "security fixes - remote token fingerprint"
    run_test test_security_regression_migrate_approved_cert "security fixes - migrate approved certificate"
    run_test test_security_regression_pki_expired_crl "security fixes - pki expired crl"
    run_test test_security_regression_completion_syntax "security fixes - completion syntax"
    run_test test_security_regression_cluster_second_relay "security fixes - cluster second relay"
    run_test test_security_regression_joiner_client_type "security fixes - joiner client type"
    run_test test_security_regression_cluster_refresh_edit "security fixes - cluster refresh edit access"
    run_test test_security_regression_move_attached_access "security fixes - move attached access"
    run_test test_security_regression_fetch_site_none "security fixes - browser fetch site"
    run_test test_security_regression_intercept_helpers "security fixes - syscall interception helpers"
    run_test test_security_regression_mount_fuse_confinement "security fixes - mount.fuse confinement"
    run_test test_security_regression_restricted_interception_full "security fixes - restricted interception full"
    run_test test_security_regression_volume_snapshot_dotdot "security fixes - volume snapshot dotdot"
    run_test test_security_regression_operation_no_resources "security fixes - operation no resources"
    run_test test_security_regression_backup_import_attached "security fixes - backup import attached"
    run_test test_security_regression_nic_vlan_restricted "security fixes - nic vlan restricted"
    run_test test_security_regression_dhcp_domain_newline "security fixes - dhcp domain newline"
    run_test test_security_regression_guestapi_cmdline "security fixes - guestapi cmdline"
    run_test test_security_regression_unpack_error_output "security fixes - unpack error output"
    run_test test_security_regression_rsync_error_output "security fixes - rsync error output"
    run_test test_security_regression_metrics_project_cache "security fixes - metrics project cache"
    run_test test_security_regression_file_device_node "security fixes - file transfer device node"
    run_test test_security_regression_file_fifo "security fixes - file transfer FIFO"
    run_test test_security_regression_ovn_uplink_address "security fixes - OVN uplink address"
    run_test test_security_regression_ovn_external_interface_removal "security fixes - OVN external interface removal"
    run_test test_security_regression_ovn_restricted_host_interfaces "security fixes - OVN restricted host interfaces"
    run_test test_security_regression_ovn_forward_nic_address "security fixes - OVN forward NIC address"
    run_test test_security_regression_ovn_uplink_allocation "security fixes - OVN uplink allocation"
    run_test test_security_regression_dependent_disk_refresh "security fixes - dependent disk refresh"
    run_test test_security_regression_backup_import_order "security fixes - backup import order"
    run_test test_security_regression_snapshot_restore_route "security fixes - OVN snapshot restore route"
    run_test test_security_regression_compressor_limit "security fixes - compressor limit"
    run_test test_security_regression_discard_bitmaps_repair "security fixes - discard bitmaps repair"
    run_test test_security_regression_vm_devices_perms "security advisories - VM devices directory permissions"
    run_test test_security_regression_instance_mount_perms "security advisories - instance mount directory permissions"
    run_test test_security_regression_inherited_profile_update "security advisories - inherited profile update restrictions"
    run_test test_security_regression_restricted_nic_lists "security advisories - NIC address list limits in restricted projects"
    run_test test_security_regression_config_key_limit "security advisories - config key limit"
    run_test test_security_regression_profile_limit_revert "security advisories - profile limit revert"
    run_test test_security_regression_migration_header_size "security fixes - migration header size"
    run_test test_security_regression_used_by_filter "security fixes - used_by filter"
}

run_cluster() {
    run_test test_clustering_enable "clustering enable"
    run_test test_clustering_membership "clustering membership"
    run_test test_clustering_containers "clustering containers"
    run_test test_clustering_storage "clustering storage"
    run_test test_clustering_storage_single_node "clustering storage single node"
    run_test test_clustering_network "clustering network"
    run_test test_clustering_publish "clustering publish"
    run_test test_clustering_profiles "clustering profiles"
    run_test test_clustering_join_api "clustering join api"
    run_test test_clustering_shutdown_nodes "clustering shutdown"
    run_test test_clustering_projects "clustering projects"
    run_test test_clustering_update_cert "clustering update cert"
    run_test test_clustering_update_cert_reversion "clustering update cert reversion"
    run_test test_clustering_join_cert_chain "clustering join cert chain"
    run_test test_clustering_address "clustering address"
    run_test test_clustering_image_replication "clustering image replication"
    run_test test_clustering_recover "clustering recovery"
    run_test test_clustering_handover "clustering handover"
    run_test test_clustering_rebalance "clustering rebalance"
    run_test test_clustering_remove_raft_node "clustering remove raft node"
    run_test test_clustering_failure_domains "clustering failure domains"
    run_test test_clustering_image_refresh "clustering image refresh"
    run_test test_clustering_evacuation "clustering evacuation"
    run_test test_clustering_healing "clustering healing"
    run_test test_clustering_instance_placement_scriptlet "clustering instance placement scriptlet"
    run_test test_clustering_move "clustering move"
    run_test test_clustering_edit_configuration "clustering config edit"
    run_test test_clustering_remove_members "clustering config remove members"
    run_test test_clustering_autotarget "clustering autotarget member"
    # run_test test_clustering_upgrade "clustering upgrade"
    run_test test_clustering_groups "clustering groups"
    run_test test_clustering_events "clustering events"
    run_test test_clustering_uuid "clustering uuid"
    run_test test_clustering_openfga "clustering OpenFGA"
}

case "${1:-""}" in
  all|"")
    run_standalone_core
    run_standalone_container
    run_standalone_network
    run_standalone_storage
    run_standalone_vm
    run_cluster
    ;;
  standalone)
    run_standalone_core
    run_standalone_container
    run_standalone_network
    run_standalone_storage
    run_standalone_vm
    ;;
  standalone_*)
    # shellcheck disable=SC2086
    run_${1}
  ;;
  cluster)
    run_cluster
    ;;
  *)
    run_test "test_${1}"
    ;;
esac

# shellcheck disable=SC2034
TEST_RESULT=success
