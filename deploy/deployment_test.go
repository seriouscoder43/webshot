package deploy_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

type object = map[string]any

func values(t *testing.T, mode string) object {
	t.Helper()
	result := object{}

	for _, name := range []string{"common", mode} {
		data, err := os.ReadFile(filepath.Join("values", name+".yaml"))
		if err != nil {
			t.Fatal(err)
		}

		var next object

		if err := yaml.Unmarshal(data, &next); err != nil {
			t.Fatal(err)
		}

		merge(result, next)
	}

	images := object{}

	for _, name := range []string{
		"webshotd",
		"captured",
		"egressd",
		"verify-isolation",
		"prepare-node",
		"migrate",
		"s3-credential-writer",
		"s3-credential-fixture",
		"postgres",
		"seaweedfs",
		"fixtures",
		"replayprobe",
		"lgtm",
	} {
		images[name] = "example/" + name + "@sha256:" + strings.Repeat("a", 64)
	}

	result["images"] = images
	result["kubeContext"] = "review-" + mode
	result["verification"].(object)["blocked"] = []string{
		"database.example:5432",
		"objects.example:443",
	}

	if mode == "prod" {
		result["observability"].(object)["otlpEndpoint"] = "https://telemetry.example"
		result["route"].(object)["hostname"] = "webshot.example"

		data, err := os.ReadFile("values/yandex.example.yaml")
		if err != nil {
			t.Fatal(err)
		}
		example := strings.NewReplacer(
			"REPLACE_BUCKET", "archive-bucket",
			"REPLACE_YANDEX_SA_ID", "aje01234567890123456",
		).Replace(string(data))

		var overlay object
		if err := yaml.Unmarshal([]byte(example), &overlay); err != nil {
			t.Fatal(err)
		}
		merge(result, overlay)
	}

	return result
}

func merge(dst, src object) {
	for key, value := range src {
		child, ok := value.(object)
		current, exists := dst[key].(object)
		if ok && exists {
			merge(current, child)
		} else {
			dst[key] = value
		}
	}
}

func render(
	t *testing.T,
	chart string,
	settings object,
	valid bool,
) []object {
	t.Helper()
	data, err := yaml.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "values.yaml")

	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(
		t.Context(),
		"helm",
		"template",
		chart,
		"charts/"+chart,
		"-f",
		path,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()

	if !valid {
		if err == nil {
			t.Fatal("unsafe configuration rendered successfully")
		}

		return nil
	}

	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, &stderr)
	}

	var objects []object
	decoder := yaml.NewDecoder(bytes.NewReader(out))

	for {
		var item object

		if err := decoder.Decode(&item); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}

		if item != nil {
			objects = append(objects, item)
		}
	}

	return objects
}

func named(t *testing.T, objects []object, kind, name string) object {
	t.Helper()

	for _, item := range objects {
		if item["kind"] == kind && item["metadata"].(object)["name"] == name {
			return item
		}
	}

	t.Fatalf("missing %s %s", kind, name)

	return nil
}

func yamlConfig(t *testing.T, config object, name string) object {
	t.Helper()
	var result object

	if err := yaml.Unmarshal([]byte(config["data"].(object)[name].(string)), &result); err != nil {
		t.Fatal(err)
	}

	return result
}

func TestDeploymentBoundaries(t *testing.T) {
	for _, mode := range []string{"dev", "prod"} {
		t.Run(
			mode,
			func(t *testing.T) {
				settings := values(t, mode)
				foundation := render(t, "foundation", settings, true)
				initialization := render(t, "initialization", settings, true)
				daemons := render(t, "daemon", settings, true)
				config := named(t, foundation, "ConfigMap", "webshot-config")
				configs := map[string]object{}

				for name := range config["data"].(object) {
					configs[name] = yamlConfig(t, config, name)
				}

				if _, exists := configs["webshot.yaml"]["pg_capture_meta_db_dsn"]; exists {
					t.Fatal("plaintext database credential in configuration")
				}

				schemaData, err := os.ReadFile("charts/foundation/values.schema.json")
				if err != nil {
					t.Fatal(err)
				}

				var schema object

				if err := json.Unmarshal(schemaData, &schema); err != nil {
					t.Fatal(err)
				}

				var checkIntegers func(properties, settings object)
				checkIntegers = func(properties, settings object) {
					for key, property := range properties {
						value, exists := settings[key]
						if !exists {
							continue
						}

						switch property.(object)["type"] {
						case "integer":
							if _, ok := value.(int); !ok {
								t.Fatalf("YAML integer became %T: %s", value, key)
							}
						case "object":
							checkIntegers(property.(object)["properties"].(object), value.(object))
						}
					}
				}
				checkIntegers(
					schema["properties"].(object)["daemon"].(object)["properties"].(object),
					configs["webshot.yaml"],
				)

				if configs["webshot.yaml"]["tracing"].(object)["endpoint"] != "http://otel-collector.webshot-observability.svc:4318/v1/traces" {
					t.Fatal("webshotd does not export traces to the telemetry collector")
				}

				adminSources := 0

				for _, rule := range named(t, foundation, "NetworkPolicy", "webshotd")["spec"].(object)["ingress"].([]any) {
					rule := rule.(object)
					ports := rule["ports"].([]any)

					if !slices.ContainsFunc(
						ports,
						func(port any) bool {
							return port.(object)["port"] == 8081
						},
					) {
						continue
					}

					from := rule["from"].([]any)
					peer := from[0].(object)
					namespace := peer["namespaceSelector"].(object)["matchLabels"].(object)["kubernetes.io/metadata.name"]
					pod := peer["podSelector"].(object)["matchLabels"].(object)["app.kubernetes.io/name"]

					if len(ports) != 1 || len(from) != 1 || namespace != "webshot-observability" || pod != "opentelemetry-collector" {
						t.Fatalf("admin port is reachable beyond the telemetry collector: %v", rule)
					}

					adminSources++
				}

				if adminSources != 1 {
					t.Fatal("telemetry collector cannot scrape webshotd metrics")
				}

				generation := configs["capture.yaml"]["generation"].(string)
				profileBytes, err := os.ReadFile("security/captured.json")
				if err != nil {
					t.Fatal(err)
				}
				profileHash := fmt.Sprintf("%x", sha256.Sum256(profileBytes))
				profilePath := "webshot/captured-" + profileHash + ".json"
				if configs["capture.yaml"]["seccomp_profile"] != profilePath {
					t.Fatal("capture profile path does not identify its exact contents")
				}
				profile := named(t, foundation, "ConfigMap", "webshot-profile-"+profileHash)
				if profile["immutable"] != true || profile["data"].(object)["security.json"] != string(profileBytes) {
					t.Fatal("mounted profile bytes or immutability differ from the reviewed profile")
				}
				installer := named(t, foundation, "DaemonSet", "webshot-profile")["spec"].(object)["template"].(object)["spec"].(object)
				if installer["automountServiceAccountToken"] != false || installer["securityContext"].(object)["runAsUser"] != 0 {
					t.Fatal("installer credential boundary is incorrect")
				}
				writes := 0
				for _, v := range installer["volumes"].([]any) {
					if host, ok := v.(object)["hostPath"].(object); ok {
						writes++
						if host["path"] != "/var/lib/kubelet/seccomp/webshot" {
							t.Fatal("installer can write outside the Webshot seccomp directory")
						}
					}
				}
				security := installer["containers"].([]any)[0].(object)["securityContext"].(object)
				if writes != 1 || security["privileged"] != false || security["allowPrivilegeEscalation"] != false || security["readOnlyRootFilesystem"] != true {
					t.Fatal("installer has unnecessary host privileges")
				}
				verification := named(t, daemons, "ConfigMap", "webshot-verification-"+generation)
				var verificationSettings object
				if err := yaml.Unmarshal([]byte(verification["data"].(object)["settings.yaml"].(string)), &verificationSettings); err != nil {
					t.Fatal(err)
				}
				if verificationSettings["seccomp_profile"] != profilePath || verificationSettings["prepare_image"] != settings["images"].(object)["prepare-node"] {
					t.Fatal("isolation-verifier and prepare-node disagree on the seccomp profile or image")
				}
				for _, namespace := range []string{"webshot-capture", "webshot-probe"} {
					var limits object
					for _, item := range foundation {
						metadata := item["metadata"].(object)
						if item["kind"] == "LimitRange" && metadata["name"] == "capture-resources" && metadata["namespace"] == namespace {
							limits = item["spec"].(object)["limits"].([]any)[0].(object)
						}
					}
					if limits == nil {
						t.Fatalf("%s has no capture resource defaults", namespace)
					}
					capture := settings["capture"].(object)
					for _, name := range []string{"default", "defaultRequest"} {
						resources := limits[name].(object)
						if resources["cpu"] != fmt.Sprint(capture["cpu"]) || resources["memory"] != fmt.Sprintf("%vGi", capture["memoryGiB"]) {
							t.Fatalf("%s %s resources differ from capture values: %v", namespace, name, resources)
						}
					}
				}
				probeQuota := named(t, foundation, "ResourceQuota", "probe-budget")
				if probeQuota["metadata"].(object)["namespace"] != "webshot-probe" || probeQuota["spec"].(object)["hard"].(object)["pods"] != "1" {
					t.Fatal("webshot-probe must have a one-Pod quota")
				}
				for _, item := range foundation {
					if item["kind"] == "ResourceQuota" && item["metadata"].(object)["namespace"] == "webshot-capture" {
						t.Fatal("a capture quota prevents Pods from waiting for the scheduler")
					}
				}
				verifier := named(t, daemons, "Deployment", "isolation-verifier")["spec"].(object)
				if verifier["replicas"] != 1 || verifier["strategy"].(object)["type"] != "Recreate" {
					t.Fatal("rollout can run two isolation-verifier replicas at once")
				}
				gate := named(t, daemons, "Job", "webshot-verify-"+generation+"-1")["spec"].(object)["template"].(object)
				if gate["metadata"].(object)["labels"].(object)["program"] == verifier["selector"].(object)["matchLabels"].(object)["program"] {
					t.Fatal("isolation-verifier selector also matches the verification Job")
				}
				admission := named(
					t,
					foundation,
					"ValidatingAdmissionPolicy",
					"webshot-capture-generation",
				)
				validations := admission["spec"].(object)["validations"].([]any)
				expression := validations[0].(object)["expression"].(string)
				if !strings.Contains(expression, generation) {
					t.Fatal("Pod admission does not require the current verification generation")
				}
				const runtimeClass = "webshot-capture-ipv4"
				class := named(t, foundation, "RuntimeClass", runtimeClass)
				if class["handler"] != runtimeClass || !strings.Contains(validations[1].(object)["expression"].(string), "runtimeClassName == '"+runtimeClass+"'") {
					t.Fatal("Pod admission must require the IPv4 capture runtime")
				}
				if mode == "dev" && named(t, daemons, "Pod", "replay-probe")["spec"].(object)["runtimeClassName"] != runtimeClass {
					t.Fatal("replay-probe must use the IPv4 capture runtime")
				}

				for _, name := range []string{"webshotd", "egressd"} {
					deployment := named(t, daemons, "Deployment", name)["spec"].(object)
					template := deployment["template"].(object)
					labels := template["metadata"].(object)["labels"].(object)
					selector := deployment["selector"].(object)["matchLabels"].(object)
					serviceSelector := named(t, foundation, "Service", name)["spec"].(object)["selector"].(object)
					if labels["program"] != name || selector["program"] != name || serviceSelector["program"] != name {
						t.Fatalf("workload selectors disagree for %s", name)
					}

					pod := template["spec"].(object)
					if pod["runtimeClassName"] == runtimeClass {
						t.Fatalf("%s cannot use the capture runtime", name)
					}
					credential := settings["credentials"].(object)["daemon"]

					if name == "egressd" {
						credential = settings["credentials"].(object)["egress"]
					}

					foundCredential := false

					for _, volume := range pod["volumes"].([]any) {
						if secret, ok := volume.(object)["secret"].(object); ok && secret["secretName"] == credential {
							foundCredential = true
						}
					}

					if !foundCredential {
						t.Fatalf("missing credential reference for %s", name)
					}

					if pod["automountServiceAccountToken"] != false {
						t.Fatalf("%s allows automatic mounting of the ServiceAccount token", name)
					}

					for _, container := range pod["containers"].([]any) {
						security := container.(object)["securityContext"].(object)
						drop := security["capabilities"].(object)["drop"].([]any)
						if security["allowPrivilegeEscalation"] != false || security["readOnlyRootFilesystem"] != true ||
							len(drop) != 1 || drop[0] != "ALL" {
							t.Fatalf("unsafe container settings in %s: %v", name, security)
						}
					}
				}

				for _, item := range append(initialization, daemons...) {
					if item["kind"] != "Job" {
						continue
					}

					spec := item["spec"].(object)
					deadline := spec["activeDeadlineSeconds"].(int)
					if deadline <= 0 || deadline > 600 || spec["backoffLimit"] != 0 {
						t.Fatalf("Job %v must have a deadline of 1 to 600 seconds and no retries", item["metadata"])
					}

					if annotations, ok := item["metadata"].(object)["annotations"].(object); ok && annotations["helm.sh/hook"] != nil {
						t.Fatal("rollout Job must not be a Helm hook")
					}
				}

				for _, item := range foundation {
					metadata := item["metadata"].(object)
					if item["kind"] == "Secret" && (metadata["namespace"] == "webshot-capture" || mode == "prod") {
						t.Fatalf("credential crosses deployment boundary: %v", metadata)
					}

					if mode == "prod" && slices.Contains(
						[]any{
							"postgres",
							"seaweedfs",
							"fixtures",
							"lgtm",
						},
						metadata["name"],
					) {
						t.Fatal("development fixture rendered in production")
					}
				}

				settings["images"].(object)["captured"] = "example/captured@sha256:" + strings.Repeat("b", 64)
				changed := named(
					t,
					render(t, "foundation", settings, true),
					"ConfigMap",
					"webshot-config",
				)
				if yamlConfig(t, changed, "capture.yaml")["generation"] == generation {
					t.Fatal("capture image change did not invalidate verification")
				}
			},
		)
	}
}

func TestVerificationInputs(t *testing.T) {
	generation := func(settings object) string {
		t.Helper()
		config := named(t, render(t, "foundation", settings, true), "ConfigMap", "webshot-config")
		return yamlConfig(t, config, "capture.yaml")["generation"].(string)
	}
	original := generation(values(t, "dev"))
	changedImage := "example/image@sha256:" + strings.Repeat("b", 64)
	for _, tc := range []struct {
		path    string
		value   any
		changes bool
	}{
		{"daemon.tracing.sample_ratio", 0.25, false},
		{"daemon.s3.bucket", "another-bucket", false},
		{"route.gateway", "another-gateway", false},
		{"images.webshotd", changedImage, false},
		{"images.egressd", changedImage, false},
		{"capture.timeoutSeconds", 35, false},
		{"capture.overheadSeconds", 50, false},
		{"capture.cpu", 2, true},
		{"capture.memoryGiB", 2, true},
		{"capture.scratchMiB", 256, true},
		{"images.captured", changedImage, true},
		{"images.verify-isolation", changedImage, true},
		{"images.prepare-node", changedImage, true},
		{"verification.revision", "2", true},
		{"verification.blocked", []string{"database.example:5432", "other.example:443"}, true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			settings := values(t, "dev")
			keys := strings.Split(tc.path, ".")
			parent := settings
			for _, key := range keys[:len(keys)-1] {
				parent = parent[key].(object)
			}
			parent[keys[len(keys)-1]] = tc.value
			if changed := generation(settings) != original; changed != tc.changes {
				t.Fatalf("generation changed = %v, want %v", changed, tc.changes)
			}
		})
	}
}

func TestDeploymentURLByteLimit(t *testing.T) {
	const defaultLimit = 32768
	for _, limit := range []int{defaultLimit, 4096} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			settings := values(t, "dev")
			if limit != defaultLimit {
				settings["daemon"].(object)["url_bytes_max"] = limit
			}

			config := named(
				t,
				render(t, "foundation", settings, true),
				"ConfigMap",
				"webshot-config",
			)
			for _, name := range []string{"webshot.yaml", "egress.yaml"} {
				if got := yamlConfig(t, config, name)["url_bytes_max"]; got != limit {
					t.Errorf("%s url_bytes_max = %v, want %d", name, got, limit)
				}
			}
		})
	}
}

func TestDeploymentRejectsUnsafeValues(t *testing.T) {
	cases := map[string]func(object){
		"mutable image": func(v object) {
			v["images"].(object)["captured"] = "example/captured:latest"
		},
		"zero CPU": func(v object) {
			v["capture"].(object)["cpu"] = 0
		},
		"missing URL byte limit": func(v object) {
			delete(v["daemon"].(object), "url_bytes_max")
		},
		"zero URL byte limit": func(v object) {
			v["daemon"].(object)["url_bytes_max"] = 0
		},
		"missing credentials": func(v object) {
			v["credentials"].(object)["daemon"] = ""
		},
		"missing context": func(v object) {
			v["kubeContext"] = ""
		},
		"missing denied endpoints": func(v object) {
			v["verification"].(object)["blocked"] = []string{}
		},
		"obsolete daemon section": func(v object) {
			v["application"] = v["daemon"]
		},
		"obsolete credential key": func(v object) {
			v["credentials"].(object)["application"] = "old-secret"
		},
		"missing telemetry endpoint": func(v object) {
			v["observability"].(object)["otlpEndpoint"] = ""
		},
		"placeholder telemetry endpoint": func(v object) {
			v["observability"].(object)["otlpEndpoint"] = "https://REPLACE_TELEMETRY_BACKEND"
		},
		"telemetry endpoint with credentials": func(v object) {
			v["observability"].(object)["otlpEndpoint"] = "https://user:secret@telemetry.example"
		},
		"obsolete setting": func(v object) {
			v["daemon"].(object)["https_only"] = false
		},
		"obsolete S3 exchange": func(v object) {
			v["daemon"].(object)["s3"].(object)["use_sts"] = true
		},
	}

	for _, mode := range []string{"dev", "prod"} {
		for name, mutate := range cases {
			t.Run(
				mode+"/"+name,
				func(t *testing.T) {
					settings := values(t, mode)
					mutate(settings)
					render(t, "foundation", settings, false)
				},
			)
		}
	}
}

func TestS3CredentialVolumes(t *testing.T) {
	part := func(t *testing.T, parts []any, name string) object {
		t.Helper()
		for _, raw := range parts {
			if item := raw.(object); item["name"] == name {
				return item
			}
		}
		t.Fatalf("Pod is missing %s", name)
		return nil
	}

	for _, source := range []string{"writer", "existingSecret"} {
		t.Run(source, func(t *testing.T) {
			settings := values(t, "prod")
			if source == "existingSecret" {
				settings["s3Credentials"] = object{"existingSecret": "rotated-s3"}
			}

			foundation := render(t, "foundation", settings, true)
			configMap := named(t, foundation, "ConfigMap", "webshot-config")["data"].(object)
			var daemonConfig object
			if err := yaml.Unmarshal([]byte(configMap["webshot.yaml"].(string)), &daemonConfig); err != nil {
				t.Fatal(err)
			}
			if daemonConfig["s3"].(object)["credentials_file"] != "/s3-credentials/credentials.json" {
				t.Fatal("webshotd was not configured to read the rotating file")
			}

			deployment := named(t, render(t, "daemon", settings, true), "Deployment", "webshotd")
			pod := deployment["spec"].(object)["template"].(object)["spec"].(object)
			containers := pod["containers"].([]any)
			volumes := pod["volumes"].([]any)
			daemonMounts := part(t, containers, "webshotd")["volumeMounts"].([]any)
			mount := part(t, daemonMounts, "s3-credentials")
			if mount["readOnly"] != true || mount["mountPath"] != "/s3-credentials" ||
				mount["subPath"] != nil {
				t.Fatal("webshotd must receive a read-only mount of the entire credential directory")
			}
			for _, volume := range daemonMounts {
				if volume.(object)["name"] == "s3-identity" {
					t.Fatal("S3 credential writer token is mounted in webshotd")
				}
			}
			db := part(t, volumes, "credentials")["secret"].(object)["items"].([]any)
			if len(db) != 2 || db[0].(object)["key"] != "capture-dsn" || db[1].(object)["key"] != "shared-dsn" {
				t.Fatal("database Secret must project only database credentials")
			}

			volume := part(t, volumes, "s3-credentials")
			if source == "existingSecret" {
				secret := volume["secret"].(object)
				items := secret["items"].([]any)
				if len(containers) != 1 || secret["secretName"] != "rotated-s3" ||
					len(items) != 1 || items[0].(object)["key"] != "credentials.json" {
					t.Fatal("rotating Secret must supply only the credential file")
				}
				return
			}

			writer := part(t, containers, "s3-credential-writer")
			writerMounts := writer["volumeMounts"].([]any)
			token := part(t, volumes, "s3-identity")["projected"].(object)["sources"].([]any)[0].(object)
			if len(writerMounts) != 3 ||
				part(t, writerMounts, "s3-credentials")["readOnly"] == true ||
				part(t, writerMounts, "s3-identity")["readOnly"] != true ||
				part(t, writerMounts, "s3-writer-config")["readOnly"] != true ||
				volume["emptyDir"].(object)["medium"] != "Memory" ||
				token["serviceAccountToken"].(object)["audience"] != "urn:webshot:s3:yandex" ||
				configMap["s3-writer.yaml"] == nil {
				t.Fatal("incorrect credential writer volumes or identity")
			}
		})
	}
}

func TestProductionRequiresAnExplicitCredentialSource(t *testing.T) {
	for _, choice := range []string{"none", "both", "missing image"} {
		t.Run(choice, func(t *testing.T) {
			settings := values(t, "prod")
			switch choice {
			case "none":
				delete(settings, "s3Credentials")
			case "both":
				settings["s3Credentials"].(object)["existingSecret"] = "other-source"
			case "missing image":
				delete(settings["images"].(object), "s3-credential-writer")
			}
			render(t, "foundation", settings, false)
		})
	}
}
