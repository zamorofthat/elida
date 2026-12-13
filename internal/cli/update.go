package cli

import (
	"fmt"
	"net/http"
	"path"
)

// releasesURL is where ELIDA's releases live. Tests point it at a local
// server.
var releasesURL = "https://github.com/zamorofthat/elida/releases"

// LatestVersion returns the tag of the latest release, such as "v1.2.3". It
// follows the redirect GitHub serves at /releases/latest, which needs no API
// token and is not rate-limited like the API.
func LatestVersion(client *http.Client) (string, error) {
	resp, err := client.Get(releasesURL + "/latest")
	if err != nil {
		return "", fmt.Errorf("asking GitHub for the latest release: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("asking GitHub for the latest release: %s", resp.Status)
	}
	tag := path.Base(resp.Request.URL.Path)
	if tag == "" || tag == "latest" || tag == "releases" {
		return "", fmt.Errorf("there is no published release yet")
	}
	return tag, nil
}
