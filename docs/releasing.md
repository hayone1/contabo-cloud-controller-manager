# Releases and Artifact Hub

This page is for the maintainers of the project. The section [Check a release](#check-a-release) is also for users who want to know that an image or a chart really comes from this project.

## Make a release

1. Set the same new version in both `charts/*/Chart.yaml` files. Change `version`, `appVersion`, the comment, and the image tag in `artifacthub.io/images`. The release workflow stops when the versions are different.
2. Describe the changes in `CHANGELOG.md` and in the annotation `artifacthub.io/changes` of each chart.
3. Merge the changes into `main`.
4. Push a tag on `main`, for example `v0.2.1`. The workflow [release.yml](../.github/workflows/release.yml) runs the tests, publishes the image and both charts, and signs them.

## Check a release

The project signs every image and every chart with [cosign](https://github.com/sigstore/cosign). The signature proves that the release workflow of this repository made the file. This command checks a chart:

You need cosign 3 or newer. Cosign 2 cannot read the new signature format and prints `no signatures found`. This command checks a chart:

```sh
cosign verify ghcr.io/hayone1/charts/contabo-cluster-autoscaler:0.2.0 \
  --certificate-identity-regexp '^https://github.com/hayone1/contabo-cloud-controller-manager/.github/workflows/release.yml@refs/tags/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

The same command works for `ghcr.io/hayone1/charts/contabo-cloud-controller-manager` and for the image `ghcr.io/hayone1/contabo-cloud-controller-manager`.

## Artifact Hub

[Artifact Hub](https://artifacthub.io) is a search site for Helm charts. Artifact Hub reads new versions of the charts from the GitHub Container Registry (GHCR) on its own.

Each chart needs this setup one time:

1. Sign in to Artifact Hub and open **Control Panel**. Then select **Add repository**.
2. Choose the kind **Helm charts**. Use the name of the chart as the name, and use `oci://ghcr.io/hayone1/charts/<chart>` as the URL.
3. Copy the repository ID that Artifact Hub shows into the file `artifacthub/<chart>/artifacthub-repo.yml`:

   ```yaml
   repositoryID: 00000000-0000-0000-0000-000000000000
   ```

4. Merge the file into `main`. The workflow [artifacthub.yml](../.github/workflows/artifacthub.yml) pushes the file to GHCR with the tag `artifacthub.io`. Artifact Hub then shows the repository as **Verified Publisher**.
