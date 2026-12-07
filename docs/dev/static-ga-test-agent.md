# Update the static-GA test Agent

The CI pin selects a prebuilt Linux `amd64` Agent for static-GA AppDB and Enterprise resources. An explicit `mdb_custom_agent_url` still builds an Agent from the archive and takes precedence over the pin. A resource's Agent image override takes precedence over both.

## Publish a versioned tag

1. Choose a known-good Agent **image digest**. Record the Agent version, source digest, and source build or test run.
2. Authenticate `crane` to the source registry and to ECR. Use an authorized publisher for `staging/mongodb-agent`.

   ```bash
	registry=268558157000.dkr.ecr.us-east-1.amazonaws.com
	aws ecr get-login-password --region us-east-1 |
	  crane auth login "$registry" --username AWS --password-stdin
	```

3. Choose a fresh `static-ga-test-<agent-version>-<build-id>` tag. Use `crane digest` to check the tag. Proceed only if the registry reports that the tag does not exist. Stop on authentication or network errors. Never overwrite a tag.

   ```bash
	source_ref='<source-registry>/<repository>@sha256:<verified-image-digest>'
	destination="$registry/staging/mongodb-agent"
	tag='static-ga-test-<agent-version>-<build-id>'
	crane digest "$destination:$tag"
	```

4. Copy the source image without rebuilding it. Read the digest back from the destination tag. Use the printed reference only if all commands succeed.

   ```bash
	(
	  set -e -o pipefail
	  crane copy "$source_ref" "$destination:$tag"
	  digest=$(crane digest "$destination:$tag")
	  test "$digest" = "${source_ref##*@}"
	  new_ref="$destination@$digest"
	  crane config --platform linux/amd64 "$new_ref" |
	    jq -e '.os == "linux" and .architecture == "amd64"'
	  printf '%s\n' "$new_ref"
	)
	```

## Change the pin and verify it

1. Set `new_ref` to the printed reference. In [`scripts/dev/contexts/static-ga-agent`](../../scripts/dev/contexts/static-ga-agent), change only the default reference in `MDB_STATIC_GA_TEST_AGENT_IMAGE`. Use `repository@sha256:...`, not the tag or an archive URL.
2. Run `e2e_om_appdb_mongodb_proxy` and `e2e_replica_set_mongodb_proxy` in `e2e_static_operator_kind_ubi_cloudqa` without `mdb_custom_agent_url`. Check that the tests pass and that both workloads request the new reference.
3. Inspect `mongodb-agent` in each AppDB and Enterprise pod. Check that the container starts and its runtime `imageID` matches the promoted image. For an image index, use the Linux `amd64` manifest digest. If the runtime reports a config digest, compare it with the manifest's `config.digest`.

   ```bash
	kubectl -n "$namespace" get pod "$pod" -o json |
	  jq '.status.containerStatuses[] | select(.name == "mongodb-agent") | {image, imageID, state}'
	crane digest --platform linux/amd64 "$new_ref"
	crane manifest --platform linux/amd64 "$new_ref" | jq -r '.config.digest'
	```

## Roll back

Keep the previous digest available in its registry. To roll back, restore the previous full reference in `scripts/dev/contexts/static-ga-agent`. Rerun both tests and compare the running Agent image IDs with the restored image. Do not move or delete versioned tags as part of a rollback.
