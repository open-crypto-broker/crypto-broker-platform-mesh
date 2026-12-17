package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/workqueue"
)

const (
	requestSecret = "crypto-broker-injection"
	profilesPath  = "/etc/crypto-broker/profiles"
	socketPath    = "/tmp/open-crypto-broker"
)

type injectionRequest struct {
	Deployment   string `json:"deployment"`
	Image        string `json:"image"`
	ProfilesYAML string `json:"profilesYaml"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx); err != nil {
		slog.Error("operator stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	// Use the operator Pod's ServiceAccount to access its own cluster.
	conf, err := rest.InClusterConfig()

	if err != nil {
		return err
	}

	local, err := kubernetes.NewForConfig(conf)

	if err != nil {
		return err
	}

	// Watch only the injection Secret. Put it into the queue.
	requests := cache.NewListWatchFromClient(local.CoreV1().RESTClient(), "secrets", "default",
		// Watch only the Secret named requestSecret.
		fields.OneTermEqualSelector("metadata.name", requestSecret)
	)
	
	informer := cache.NewSharedInformer(requests, &corev1.Secret{}, 0)

	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	_, err = informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { queue.Add(requestSecret) },
		UpdateFunc: func(any, any) { queue.Add(requestSecret) },
	})

	if err != nil {
		return err
	}

	// Run goroutine that will listen for injection requests and put them into the queue.
	go informer.Run(ctx.Done())
	defer queue.ShutDown()

	if !cache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
		return fmt.Errorf("request Secret cache did not sync")
	}

	stopShutdown := context.AfterFunc(ctx, queue.ShutDown)
	defer stopShutdown()

	// Process injection requests from the queue.
	for {
		key, shutdown := queue.Get()

		if shutdown {
			return nil
		}

		object, exists, err := informer.GetStore().GetByKey("default/" + key)

		if err == nil && exists {
			secret := object.(*corev1.Secret)
			err = inject(ctx, secret.Data["kubeconfig"])
		}

		if err != nil {
			slog.Error("injection failed; retrying", "error", err)
			queue.AddRateLimited(key)
		} else {
			queue.Forget(key)
		}

		queue.Done(key)
	}
}

// parseRequest reads consumer connection details from a standard kubeconfig.
// Its crypto-broker extension supplies the deployment, image and Profiles.yaml.
func parseRequest(data []byte) (*rest.Config, string, injectionRequest, error) {
	var request injectionRequest
	conf, err := clientcmd.Load(data)

	if err != nil {
		return nil, "", request, err
	}

	if err = clientcmd.Validate(*conf); err != nil {
		return nil, "", request, err
	}

	extension, ok := conf.Extensions["crypto-broker"].(*runtime.Unknown)

	if !ok {
		return nil, "", request, fmt.Errorf("kubeconfig requires a crypto-broker extension")
	}

	if err = json.Unmarshal(extension.Raw, &request); err != nil {
		return nil, "", request, err
	}

	if request.Deployment == "" || request.Image == "" || request.ProfilesYAML == "" {
		return nil, "", request, fmt.Errorf("extension requires deployment, image and profilesYaml")
	}

	loader := clientcmd.NewNonInteractiveClientConfig(*conf, conf.CurrentContext, &clientcmd.ConfigOverrides{}, nil)
	target, err := loader.ClientConfig()

	if err != nil {
		return nil, "", request, err
	}

	// Require an embedded bearer token to access the consumer cluster.
	if target.BearerToken == "" || target.ExecProvider != nil || target.AuthProvider != nil ||
		target.CertFile != "" || len(target.CertData) != 0 || target.Username != "" || target.Password != "" {
		return nil, "", request, fmt.Errorf("consumer kubeconfig must use an embedded bearer token")
	}

	namespace, _, err := loader.Namespace()
	target.Timeout = 15 * time.Second

	return target, namespace, request, err
}

// inject can also be called by a future listener receiving remote Platform Mesh requests.
func inject(ctx context.Context, data []byte) error {
	conf, namespace, request, err := parseRequest(data)

	if err != nil {
		return fmt.Errorf("invalid request: %w", err)
	}

	// This client accesses the consumer cluster using the supplied token and RBAC permissions.
	target, err := kubernetes.NewForConfig(conf)

	if err != nil {
		return err
	}

	if err = apply(ctx, target, namespace, request); err != nil {
		return err
	}

	slog.Info("injection applied; consumer Pod will roll out", "namespace", namespace, "deployment", request.Deployment)
	return nil
}

func apply(ctx context.Context, target kubernetes.Interface, namespace string, request injectionRequest) error {
	_, err := target.AppsV1().Deployments(namespace).Get(ctx, request.Deployment, metav1.GetOptions{}); 
	if err != nil {
		return err
	}

	// Create or update Profiles.yaml in the consumer namespace; leave unchanged content alone.
	name := request.Deployment + "-crypto-broker-profiles"
	configMaps := target.CoreV1().ConfigMaps(namespace)
	configMap, err := configMaps.Get(ctx, name, metav1.GetOptions{})

	if apierrors.IsNotFound(err) {
		_, err = configMaps.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Data:       map[string]string{"Profiles.yaml": request.ProfilesYAML},
		}, metav1.CreateOptions{})
	} else if err == nil && configMap.Data["Profiles.yaml"] != request.ProfilesYAML {
		if configMap.Data == nil {
			configMap.Data = make(map[string]string)
		}

		configMap.Data["Profiles.yaml"] = request.ProfilesYAML
		_, err = configMaps.Update(ctx, configMap, metav1.UpdateOptions{})
	}

	if err != nil {
		return fmt.Errorf("ensure profiles ConfigMap: %w", err)
	}

	patch, err := deploymentPatch(request, name)

	if err != nil {
		return err
	}

	// Merge the sidecar and volumes into the existing template, preserving PostgreSQL.
	// Kubernetes replaces the Pod when that template changes.
	_, err = target.AppsV1().Deployments(namespace).Patch(ctx, request.Deployment,
		types.StrategicMergePatchType, patch, metav1.PatchOptions{})

	return err
}

func deploymentPatch(request injectionRequest, configMapName string) ([]byte, error) {
	// Create profiles checksum. A changed checksum updates the Pod template and triggers a Kubernetes rollout.
	checksum := fmt.Sprintf("%x", sha256.Sum256([]byte(request.ProfilesYAML)))

	return json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{
		"metadata": map[string]any{"annotations": map[string]string{"open-crypto-broker.io/profiles-sha256": checksum}},
		"spec": map[string]any{
			"securityContext": map[string]any{"fsGroup": 1000},
			"containers": []corev1.Container{
				{Name: "postgres", VolumeMounts: []corev1.VolumeMount{{Name: "crypto-broker-socket", MountPath: socketPath}}},
				{
					Name: "crypto-broker-server", Image: request.Image, ImagePullPolicy: corev1.PullIfNotPresent,
					Env: []corev1.EnvVar{
						{Name: "CRYPTO_BROKER_PROFILES_DIR", Value: profilesPath},
						{Name: "CRYPTO_BROKER_APP_ENV", Value: "dev"},
						{Name: "OTEL_TRACES_EXPORTER", Value: "none"},
						{Name: "OTEL_METRICS_EXPORTER", Value: "none"},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "crypto-broker-profiles", MountPath: profilesPath, ReadOnly: true},
						{Name: "crypto-broker-socket", MountPath: socketPath},
					},
				},
			},

			// Mount Profiles.yaml from the ConfigMap and share a Unix socket directory between containers.
			"volumes": []corev1.Volume{
				{Name: "crypto-broker-profiles", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: configMapName},
					Items:                []corev1.KeyToPath{{Key: "Profiles.yaml", Path: "Profiles.yaml"}},
				}}},
				{Name: "crypto-broker-socket", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			},
		},
	}}})
}
