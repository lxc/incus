(move-instances)=
# How to move existing Incus instances between servers

To move an instance from one Incus server to another, use the [`incus move`](incus_move.md) command:

    incus move [<source_remote>:]<source_instance_name> <target_remote>:[<target_instance_name>]

```{note}
When moving a container, you must stop it first.
See {ref}`live-migration-containers` for more information.

When moving a virtual machine, you must either enable {ref}`live-migration-vms` or stop it first.
```

Alternatively, you can use the [`incus copy`](incus_copy.md) command if you want to duplicate the instance:

    incus copy [<source_remote>:]<source_instance_name> <target_remote>:[<target_instance_name>]

In both cases, you don't need to specify the source remote if it is your default remote, and you can leave out the target instance name if you want to use the same instance name.
If you want to move the instance to a specific cluster member, specify it with the `--target` flag.
In this case, do not specify the source and target remote.

When a virtual machine moves to another cluster member, custom volumes on a local storage pool that have `migration.follow_instance` set to `true` are moved along with it.
Such a volume can only be attached to a single virtual machine.

You can add the `--mode` flag to choose a transfer mode, depending on your network setup:

`pull` (default)
: Instruct the target server to connect to the source server and pull the respective instance.

`push`
: Instruct the source server to connect to the target server and push the instance.

`relay`
: Instruct the client to connect to both the source and the target server and transfer the data through the client.

In a restricted project, `pull` and `push` mode are only allowed if the server they connect to is listed in {config:option}`project-restricted:restricted.migrations.servers`.

If you need to adapt the configuration for the instance to run on the target server, you can either specify the new configuration directly (using `--config`, `--device`, `--storage` or `--target-project`) or through profiles (using `--no-profiles` or `--profile`). See [`incus move --help`](incus_move.md) for all available flags.

(live-migration)=
## Live migration

Live migration means migrating an instance while it is running.
This method is supported for virtual machines.
For containers, there is limited support.

(live-migration-vms)=
### Live migration for virtual machines

Virtual machines can be moved to another server while they are running, thus without any downtime.

To allow for live migration, you must enable support for stateful migration.
To do so, ensure the following configuration:

* Set {config:option}`instance-migration:migration.stateful` to `true` on the instance.

A live migration within a cluster can also move the instance to another project, by combining
`--target-project` with `--target`.
The instance must move to a different cluster member, and its devices must resolve to the same
set in the target project, because a running instance can't be given a different device set.
Attached custom volumes marked `dependent` move with the instance, other custom volumes don't.
If the two projects don't share their custom volumes ({config:option}`project-features:features.storage.volumes`),
the move is refused while a custom volume that isn't `dependent` is attached.
If they do share them, the move is refused for an instance with a `dependent` volume on a storage pool
that is available from all cluster members.

(live-migration-containers)=
### Live migration for containers

For containers, there is limited support for live migration using [{abbr}`CRIU (Checkpoint/Restore in Userspace)`](https://criu.org/).
However, because of extensive kernel dependencies, only very basic containers (non-`systemd` containers without a network device) can be migrated reliably.
In most real-world scenarios, you should stop the container, move it over and then start it again.

If you want to use live migration for containers, you must first make sure that CRIU is installed on both systems.

To optimize the memory transfer for a container, set the {config:option}`instance-migration:migration.incremental.memory` property to `true` to make use of the pre-copy features in CRIU.
With this configuration, Incus instructs CRIU to perform a series of memory dumps for the container.
After each dump, Incus sends the memory dump to the specified remote.
In an ideal scenario, each memory dump will decrease the delta to the previous memory dump, thereby increasing the percentage of memory that is already synced.
When the percentage of synced memory is equal to or greater than the threshold specified via {config:option}`instance-migration:migration.incremental.memory.goal`, or the maximum number of allowed iterations specified via {config:option}`instance-migration:migration.incremental.memory.iterations` is reached, Incus instructs CRIU to perform a final memory dump and transfers it.
