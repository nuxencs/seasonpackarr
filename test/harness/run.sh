#!/usr/bin/env bash
# Runs the integration and end-to-end tests against real daemons in Docker Compose.
#
# Usage:
#   run.sh                   run the default integration entries (the CI set)
#   run.sh all               run the default entries and the middle qBittorrent versions
#   run.sh e2e               run every end-to-end entry
#   run.sh <entry>...        run the named entries, for example qbit-4.3.9 or e2e-qbit
#   run.sh list [all|e2e]    print the entries as a JSON array
#
# Each entry starts fresh daemons and a fresh /data volume, runs its tests in
# strict mode, saves the daemon logs and the container exit states to
# artifacts/<entry> when it fails, and removes its containers and volumes. An
# integration entry runs one client's integration tests. An end-to-end entry
# e2e-<client> runs that client's end-to-end tests with autobrr, the
# seasonpackarr image, and the newest integration version of the client. The
# end-to-end entry e2e-search runs the search tests with Prowlarr, the
# seasonpackarr image, and the newest qBittorrent.
set -euo pipefail

# Oldest and newest supported version of each client. Bump the newest by hand.
default_entries=(
	qbit-4.3.9 qbit-5.2.4
	transmission-4.0.6 transmission-4.1.3
	deluge-1.3.15 deluge-2.0.3 deluge-2.2.0
)
# Middle versions that only `all` runs. hotio publishes no 4.4.x image.
extra_entries=(qbit-4.5.5 qbit-4.6.7 qbit-5.0.5 qbit-5.1.4)
# End-to-end entries that only `e2e` runs.
e2e_entries=(e2e-qbit e2e-transmission e2e-deluge e2e-search)
# Every entry seeds its download test from this qBittorrent. Bump it with the newest qBittorrent entry.
export SEEDER_IMAGE=ghcr.io/hotio/qbittorrent:release-5.2.4

harness_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo_root=$(cd "$harness_dir/../.." && pwd)
artifacts_dir="$harness_dir/artifacts"
# One project per checkout, so two worktrees can run at the same time.
project="seasonpackarr-harness-$(printf '%s' "$repo_root" | cksum | cut -d ' ' -f 1)"

# usage prints the Usage lines of the header comment, lines 4 to 9 of this file.
usage() {
	sed -n '4,9s/^# \{0,1\}//p' "${BASH_SOURCE[0]}" >&2
	exit 2
}

json_array() {
	local separator=''
	printf '['
	for item in "$@"; do
		printf '%s"%s"' "$separator" "$item"
		separator=','
	done
	printf ']\n'
}

is_known_entry() {
	local known
	for known in "${default_entries[@]}" "${extra_entries[@]}" "${e2e_entries[@]}"; do
		[[ $known == "$1" ]] && return 0
	done
	return 1
}

# newest_entry prints the newest default entry of client $1. default_entries
# lists the versions of each client from oldest to newest.
newest_entry() {
	local entry newest=''
	for entry in "${default_entries[@]}"; do
		[[ $entry == "$1"-* ]] && newest=$entry
	done
	printf '%s' "$newest"
}

# configure_entry sets client, e2e, e2e_overlays, test_pattern, test_tags,
# test_package, log_files, and the image variables that the compose overlays
# read. e2e_overlays lists the compose files after compose.e2e.yaml. log_files
# lists <service>:<path> entries for daemon logs that are not on stdout.
configure_entry() {
	e2e='' e2e_overlays=()
	test_tags=integration test_package=./internal/torrentclient
	log_files=(seeder:/config/data/logs/qbittorrent.log)
	case $1 in
	e2e-search)
		configure_entry "$(newest_entry qbit)"
		e2e=1 e2e_overlays=(compose.prowlarr.yaml)
		test_tags=e2e test_package=./test/e2e
		test_pattern=SearchE2E_
		;;
	e2e-*)
		local newest
		newest=$(newest_entry "${1#e2e-}")
		[[ -n $newest ]] || {
			printf 'no integration entry for %s\n' "$1" >&2
			exit 2
		}
		configure_entry "$newest"
		e2e=1 e2e_overlays=(compose.autobrr.yaml)
		test_tags=e2e test_package=./test/e2e
		# TestQbitDaemon_ becomes TestQbitE2E_.
		test_pattern=${test_pattern%Daemon_}E2E_
		;;
	qbit-*)
		client=qbit
		test_pattern=QbitDaemon_
		log_files+=(qbit:/config/data/logs/qbittorrent.log)
		QBIT_IMAGE="ghcr.io/hotio/qbittorrent:release-${1#qbit-}"
		if [[ $1 == qbit-4.3.9 ]]; then
			# hotio publishes 4.3.9 only under the moving legacy tag.
			QBIT_IMAGE=ghcr.io/hotio/qbittorrent:legacy@sha256:d32eb9f62a4f70878a2268cb479b2a4034a18b9ee42e26193909fedde5b1ad96
		fi
		export QBIT_IMAGE
		;;
	transmission-*)
		client=transmission
		test_pattern=TransmissionDaemon_
		# transmission-daemon -f logs to the container output, which save_logs captures.
		# Plain version tags move with every weekly rebuild. The build tags do not.
		# ghcr.io, not lscr.io, so the GHCR login of the integration workflow applies.
		case $1 in
		transmission-4.0.6) TRANSMISSION_IMAGE=ghcr.io/linuxserver/transmission:4.0.6-r4-ls311 ;;
		transmission-4.1.3) TRANSMISSION_IMAGE=ghcr.io/linuxserver/transmission:4.1.3-r0-ls363 ;;
		*)
			printf 'no Transmission image for %s\n' "$1" >&2
			exit 2
			;;
		esac
		export TRANSMISSION_IMAGE
		;;
	deluge-*)
		client=deluge
		test_pattern=DelugeDaemon_
		# deluged --do-not-daemonize logs to the container output.
		# deluge/Dockerfile installs the exact Debian package version.
		case $1 in
		deluge-1.3.15) DELUGE_DEBIAN_RELEASE=buster DELUGE_PACKAGE_VERSION=1.3.15-2 DELUGE_CLIENT_TYPE=deluge-v1 ;;
		deluge-2.0.3) DELUGE_DEBIAN_RELEASE=bookworm DELUGE_PACKAGE_VERSION=2.0.3-4 DELUGE_CLIENT_TYPE=deluge-v2 ;;
		deluge-2.2.0) DELUGE_DEBIAN_RELEASE=trixie DELUGE_PACKAGE_VERSION=2.2.0-1 DELUGE_CLIENT_TYPE=deluge-v2 ;;
		*)
			printf 'no Deluge package for %s\n' "$1" >&2
			exit 2
			;;
		esac
		export DELUGE_DEBIAN_RELEASE DELUGE_PACKAGE_VERSION DELUGE_CLIENT_TYPE
		;;
	esac
}

compose() {
	local files=(--file "$harness_dir/compose.yaml" --file "$harness_dir/compose.$client.yaml")
	local overlay
	if [[ -n $e2e ]]; then
		for overlay in compose.e2e.yaml "${e2e_overlays[@]}"; do
			files+=(--file "$harness_dir/$overlay")
		done
	fi
	docker compose --project-directory "$harness_dir" --project-name "$project" "${files[@]}" "$@"
}

# run_tests runs the tests of the configured entry in the test container.
run_tests() {
	local listed run=(compose run --rm)
	# go test passes when -run matches no test, so check that the pattern lists one.
	listed=$(compose run --rm -T test go test -tags="$test_tags" -list "$test_pattern" "$test_package") || {
		printf '%s\n' "$listed" >&2
		return 1
	}
	if ! grep -q '^Test' <<<"$listed"; then
		printf 'no test in %s matches %s\n' "$test_package" "$test_pattern" >&2
		return 1
	fi
	# --use-aliases lets autobrr and Prowlarr reach the torrent server of the test at "test".
	[[ -z $e2e ]] || run+=(--use-aliases)
	"${run[@]}" test go test -tags="$test_tags" -count=1 -v -run "$test_pattern" "$test_package"
}

teardown() {
	[[ -n ${client:-} ]] || return 0
	local output
	if ! output=$(compose down --volumes --remove-orphans --timeout 30 2>&1); then
		printf 'teardown of %s failed:\n%s\n' "$project" "$output" >&2
	fi
}

save_logs() {
	local dir="$artifacts_dir/$1" service log_file id summary container_status code
	mkdir -p "$dir"
	for service in $(compose ps --all --services); do
		[[ $service == test ]] && continue
		compose logs --no-color --timestamps "$service" >"$dir/$service.log" 2>&1 || true
		# The exit state shows a container that stopped early, for example with a failed start.
		# Under set -e a failed read would end the runner, so it skips the container.
		id=$(compose ps --all --quiet "$service" 2>/dev/null | head -n 1) || continue
		[[ -n $id ]] || continue
		docker inspect --format '{{json .State}}' "$id" >"$dir/$service.state.json" 2>/dev/null || true
		summary=$(docker inspect --format '{{.State.Status}} {{.State.ExitCode}} oom={{.State.OOMKilled}}{{with .State.Health}} health={{.Status}}{{end}}' "$id" 2>/dev/null) || continue
		printf '%s: %s\n' "$service" "$summary" >>"$dir/containers.txt"
		# The job log shows only the compose output, so the runner prints the last log lines of each failed container.
		read -r container_status code _ <<<"$summary"
		if [[ $container_status == exited && $code != 0 ]]; then
			printf '%s exited with code %s, last log lines:\n' "$service" "$code" >&2
			tail -n 20 "$dir/$service.log" >&2 || true
		fi
	done
	[[ ! -f $dir/containers.txt ]] || {
		printf 'container states:\n' >&2
		cat "$dir/containers.txt" >&2
	}
	# The service prefix keeps the seeder and qbit logs apart.
	for log_file in "${log_files[@]}"; do
		compose cp "$log_file" "$dir/${log_file%%:*}-$(basename "$log_file")" >/dev/null 2>&1 || true
	done
	printf 'saved daemon logs to %s\n' "$dir" >&2
}

# Registries limit bursts of pulls from shared CI addresses, so a failed pull gets two more tries.
pull_images() {
	local attempt
	for attempt in 1 2 3; do
		compose pull --quiet --ignore-buildable && return 0
		[[ $attempt -lt 3 ]] || return 1
		printf 'image pull failed, retrying in %ss\n' $((attempt * 10)) >&2
		sleep $((attempt * 10))
	done
}

run_entry() {
	local entry=$1 status
	configure_entry "$entry"
	printf '\n==> %s\n' "$entry"
	rm -rf "${artifacts_dir:?}/$entry"
	# A killed earlier run can leave containers and volumes behind.
	teardown
	if pull_images &&
		compose build &&
		run_tests; then
		status=0
	else
		status=$?
		save_logs "$entry"
	fi
	teardown
	return "$status"
}

case ${1:-} in
list)
	[[ $# -le 2 ]] || usage
	case ${2:-} in
	'') json_array "${default_entries[@]}" ;;
	all) json_array "${default_entries[@]}" "${extra_entries[@]}" ;;
	e2e) json_array "${e2e_entries[@]}" ;;
	*) usage ;;
	esac
	exit 0
	;;
-h | --help) usage ;;
'') entries=("${default_entries[@]}") ;;
all)
	[[ $# -eq 1 ]] || usage
	entries=("${default_entries[@]}" "${extra_entries[@]}")
	;;
e2e)
	[[ $# -eq 1 ]] || usage
	entries=("${e2e_entries[@]}")
	;;
*) entries=("$@") ;;
esac

for entry in "${entries[@]}"; do
	if ! is_known_entry "$entry"; then
		printf 'unknown entry %s, known entries: %s %s %s\n' "$entry" "${default_entries[*]}" "${extra_entries[*]}" "${e2e_entries[*]}" >&2
		exit 2
	fi
done

GO_IMAGE=$(awk '$1 == "FROM" && $2 ~ /^golang:/ { print $2; exit }' "$repo_root/Dockerfile")
[[ -n $GO_IMAGE ]] || {
	echo "no golang image in $repo_root/Dockerfile" >&2
	exit 1
}
export GO_IMAGE
docker volume create seasonpackarr-harness-go-cache >/dev/null

# The end-to-end entries share one seasonpackarr image. The release workflow
# publishes the image from ci.Dockerfile, so the tests run that build.
for entry in "${entries[@]}"; do
	if [[ $entry == e2e-* ]]; then
		export SEASONPACKARR_IMAGE="$project-seasonpackarr:e2e"
		printf '\n==> build %s\n' "$SEASONPACKARR_IMAGE"
		docker build --file "$repo_root/ci.Dockerfile" --tag "$SEASONPACKARR_IMAGE" "$repo_root"
		break
	fi
done

trap teardown EXIT
trap 'exit 130' INT TERM

failed=()
for entry in "${entries[@]}"; do
	run_entry "$entry" || failed+=("$entry")
done

printf '\nentries: %s\n' "${entries[*]}"
if [[ ${#failed[@]} -gt 0 ]]; then
	printf 'failed: %s\n' "${failed[*]}" >&2
	exit 1
fi
echo 'all entries passed'
