package v1alpha1

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/SwissDataScienceCenter/amalthea/internal/common"
	"github.com/SwissDataScienceCenter/amalthea/internal/controller/config"
	"gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// NOTE: changing these constant values will result in breaking changes or restarts in existing sessions when a new operator is released
// We should prefix reserved names like below with `amalthea-` and then add checks in our spec to prevent people from naming things where they
// start with the same `amalthea-` prefix.
const prefix string = "amalthea-"
const SessionContainerName string = prefix + "session"
const servicePortName string = prefix + "http"
const serviceMetaPortName string = prefix + "http-meta"
const servicePort int32 = 80
const sessionVolumeName string = prefix + "volume"
const shmVolumeName string = prefix + "dev-shm"
const tunnelContainerName string = "tunnel"
const tunnelServiceName string = prefix + "tunnel"
const TunnelIngressPathSuffix string = "__amalthea__/tunnel"
const authenticatedPort int32 = 65535
const AuthProxyMetaPort int32 = 65534
const secondProxyPort int32 = 65533
const RemoteSessionControllerPort int32 = 65532
const TunnelPort int32 = 65531

var sidecarsImage string = getSidecarsImage()
var authproxyImage string = getAuthproxyImage()
var rcloneStorageClass string = getStorageClass()
var rcloneDefaultStorage resource.Quantity = resource.MustParse("1Gi")
var useNoneSameSiteSessionCookie = getUseNoneSameSiteSessionCookie()

const rcloneStorageSecretNameAnnotation = "csi-rclone.dev/secretName"

const oneMebiByte int64 = 1024 * 1024

func (cr *AmaltheaSession) SessionVolumes() ([]v1.Volume, []v1.VolumeMount) {
	pvc := cr.PVC()
	volumes := []v1.Volume{
		{
			Name: sessionVolumeName,
			VolumeSource: v1.VolumeSource{
				PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
					ClaimName: pvc.Name,
				},
			},
		},
	}
	volumeMounts := []v1.VolumeMount{
		{
			Name:      sessionVolumeName,
			MountPath: cr.Spec.Session.Storage.MountPath,
		},
	}

	if cr.Spec.Session.ShmSize != nil {
		volumes = append(volumes,
			v1.Volume{
				Name: shmVolumeName,
				VolumeSource: v1.VolumeSource{
					EmptyDir: &v1.EmptyDirVolumeSource{
						Medium:    v1.StorageMediumMemory,
						SizeLimit: cr.Spec.Session.ShmSize,
					},
				},
			},
		)
		volumeMounts = append(volumeMounts,
			v1.VolumeMount{
				Name:      shmVolumeName,
				MountPath: "/dev/shm",
			},
		)
	}

	return volumes, volumeMounts
}

func (cr *AmaltheaSession) Pod(cfg config.AmaltheaSessionConfiguration) (*v1.PodSpec, error) {
	_, dsVols, dsVolMounts := cr.DataSources()
	cloneInit := cr.cloneInit()
	sessionVols, sessionMounts := cr.SessionVolumes()

	var auth = manifests{}
	// auth containers are only for interactive sessions
	if cr.Spec.SessionType != SessionTypeNonInteractive {
		var err error
		auth, err = cr.auth()
		if err != nil {
			return nil, err
		}
	}

	volumes := []v1.Volume{} //nolint:prealloc
	volumes = append(volumes, sessionVols...)
	volumes = append(volumes, cloneInit.Volumes...)
	volumes = append(volumes, cr.Spec.ExtraVolumes...)
	volumes = append(volumes, dsVols...)
	volumes = append(volumes, auth.Volumes...)

	volumeMounts := []v1.VolumeMount{} //nolint:prealloc
	volumeMounts = append(volumeMounts, sessionMounts...)
	volumeMounts = append(volumeMounts, cr.Spec.Session.ExtraVolumeMounts...)
	volumeMounts = append(volumeMounts, dsVolMounts...)

	initContainers := []v1.Container{} //nolint:prealloc
	initContainers = append(initContainers, cloneInit.Containers...)
	initContainers = append(initContainers, cr.Spec.ExtraInitContainers...)

	// Create the main session container
	sessionContainer := cr.sessionContainer(volumeMounts, cfg)

	containers := []v1.Container{}
	containers = append(containers, sessionContainer)
	containers = append(containers, auth.Containers...)
	if cr.Spec.SessionLocation == Remote {
		containers = append(containers, cr.tunnelContainer())
	}
	containers = append(containers, cr.Spec.ExtraContainers...)

	containers = withProxyEnv(cr.Spec.Proxy, containers)
	initContainers = withProxyEnv(cr.Spec.Proxy, initContainers)

	imagePullSecrets := []v1.LocalObjectReference{}
	for _, sec := range cr.Spec.ImagePullSecrets {
		imagePullSecrets = append(imagePullSecrets, v1.LocalObjectReference{Name: sec.Name})
	}

	pod := v1.PodSpec{
		ServiceAccountName:           cr.Spec.ServiceAccountName,
		EnableServiceLinks:           ptr.To(false),
		AutomountServiceAccountToken: ptr.To(false),
		SecurityContext: &v1.PodSecurityContext{
			FSGroup: &cr.Spec.Session.RunAsGroup,
			// Required by the "restricted" Pod Security Standard. Containers that set their own
			// seccomp profile (e.g. user-provided extra containers) still override this.
			SeccompProfile: &v1.SeccompProfile{Type: v1.SeccompProfileTypeRuntimeDefault},
		},
		Containers:        containers,
		InitContainers:    initContainers,
		Volumes:           volumes,
		Tolerations:       cr.Spec.Tolerations,
		NodeSelector:      cr.Spec.NodeSelector,
		Affinity:          cr.Spec.Affinity,
		PriorityClassName: cr.Spec.PriorityClassName,
		ImagePullSecrets:  imagePullSecrets,
	}

	if cfg.ClusterType == config.OpenShift {
		pod.DeprecatedServiceAccount = pod.ServiceAccountName
	}
	return &pod, nil
}

func (cr *AmaltheaSession) Job(cfg config.AmaltheaSessionConfiguration) (batchv1.Job, error) {
	pod, err := cr.Pod(cfg)
	if err != nil {
		return batchv1.Job{}, err
	}

	pod.RestartPolicy = v1.RestartPolicyNever

	// use MaxAge (amount of time until a session gets terminated) to set maximum job runtime
	var activeTTL *int64
	if cr.Spec.Culling.MaxAge.Seconds() > 0 {
		activeTTL = ptr.To(int64(cr.Spec.Culling.MaxAge.Seconds()))
	}

	jobLabels := cr.childLabels()
	annotations := map[string]string{}
	for key := range cr.Spec.Template.Metadata.Annotations {
		annotations[key] = cr.Spec.Template.Metadata.Annotations[key]
	}
	// Add the annotations for the run ID and the session UID
	if cr.Status.RunID != "" {
		annotations["renku.io/run_id"] = cr.Status.RunID
	}
	uid := string(cr.GetUID())
	if uid != "" {
		annotations["renku.io/session_uid"] = uid
	}

	job := batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:        cr.JobName(),
			Namespace:   cr.Namespace,
			Labels:      jobLabels,
			Annotations: annotations,
		},
		Spec: batchv1.JobSpec{
			Parallelism:  ptr.To(int32(1)),
			Completions:  ptr.To(int32(1)),
			BackoffLimit: ptr.To(int32(0)),
			// Ignore pod failures due to pod disruption (preemption): scheduling disruptions do not count as a pod failure.
			PodFailurePolicy: &batchv1.PodFailurePolicy{
				Rules: []batchv1.PodFailurePolicyRule{
					{
						Action: batchv1.PodFailurePolicyActionIgnore,
						OnPodConditions: []batchv1.PodFailurePolicyOnPodConditionsPattern{
							{Type: v1.DisruptionTarget, Status: v1.ConditionTrue},
						},
					},
				},
			},
			ActiveDeadlineSeconds: activeTTL,
			Suspend:               &cr.Spec.Hibernated,
			Template: v1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      jobLabels,
					Annotations: annotations,
				},
				Spec: *pod,
			},
		},
	}

	return job, nil
}

// StatefulSet returns a AmaltheaSession StatefulSet object
func (cr *AmaltheaSession) StatefulSet(cfg config.AmaltheaSessionConfiguration) (appsv1.StatefulSet, error) {
	replicas := int32(1)
	if cr.Spec.Hibernated {
		replicas = 0
	}

	pod, err := cr.Pod(cfg)
	if err != nil {
		return appsv1.StatefulSet{}, err
	}

	stsLabels := cr.childLabels()
	annotations := map[string]string{}
	for key := range cr.Spec.Template.Metadata.Annotations {
		annotations[key] = cr.Spec.Template.Metadata.Annotations[key]
	}
	// Add the annotations for the run ID and the session UID
	if cr.Status.RunID != "" {
		annotations["renku.io/run_id"] = cr.Status.RunID
	}
	uid := string(cr.GetUID())
	if uid != "" {
		annotations["renku.io/session_uid"] = uid
	}

	sts := appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        cr.Name,
			Namespace:   cr.Namespace,
			Labels:      stsLabels,
			Annotations: annotations,
		},
		Spec: appsv1.StatefulSetSpec{
			// NOTE: Parallel pod management policy is important
			// If set to default (i.e. not parallel) K8s waits for the pod to become ready before restarting on updates
			PodManagementPolicy: appsv1.ParallelPodManagement,
			Replicas:            &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: selectorLabels(cr.Name),
			},
			Template: v1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      stsLabels,
					Annotations: annotations,
				},
				Spec: *pod,
			},
		},
	}
	// Set the termination grace period for remote sessions to 60 seconds
	if cr.Spec.SessionLocation == Remote {
		sts.Spec.Template.Spec.TerminationGracePeriodSeconds = ptr.To(int64(60))
	}
	return sts, nil
}

// Service returns a AmaltheaSession Service object
func (cr *AmaltheaSession) Service() v1.Service {
	targetPort := cr.Spec.Session.Port
	if cr.Spec.Authentication != nil && cr.Spec.Authentication.Enabled {
		targetPort = authenticatedPort
	}

	svc := v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        cr.Name,
			Namespace:   cr.Namespace,
			Labels:      cr.childLabels(),
			Annotations: cr.Spec.Template.Metadata.Annotations,
		},
		Spec: v1.ServiceSpec{
			Selector: selectorLabels(cr.Name),
			Ports: []v1.ServicePort{
				{
					Protocol:   v1.ProtocolTCP,
					Name:       servicePortName,
					Port:       servicePort,
					TargetPort: intstr.FromInt32(targetPort),
				},
				{
					Protocol:   v1.ProtocolTCP,
					Name:       serviceMetaPortName,
					Port:       AuthProxyMetaPort,
					TargetPort: intstr.FromInt32(AuthProxyMetaPort),
				},
			},
		},
	}
	if cr.Spec.SessionLocation == Remote {
		// NOTE: In order to connect through the reverse tunnel,
		// we need to have the tunnel established so we publish
		// the service without the pod being ready
		svc.Spec.PublishNotReadyAddresses = true
		svc.Spec.Ports = append(svc.Spec.Ports, v1.ServicePort{
			Protocol:   v1.ProtocolTCP,
			Name:       tunnelServiceName,
			Port:       TunnelPort,
			TargetPort: intstr.FromString(tunnelServiceName),
		})
	}
	return svc
}

// The path prefix for the session
func (cr *AmaltheaSession) urlPath() string {
	sessionPath := cr.Spec.Session.URLPath
	// NOTE: If the url does not end with "/" then the oauth2proxy proxies only the exact path
	// and does not proxy subpaths
	if !strings.HasSuffix(sessionPath, "/") {
		sessionPath = sessionPath + "/"
	}
	return sessionPath
}

// The path prefix from the ingress spec for the session
func (cr *AmaltheaSession) ingressPathPrefix() string {
	if cr.Spec.Ingress == nil {
		return "/"
	}
	ingressPath := cr.Spec.Ingress.PathPrefix
	// NOTE: If the url does not end with "/" then the oauth2proxy proxies only the exact path
	// and does not proxy subpaths
	if !strings.HasSuffix(ingressPath, "/") {
		ingressPath = ingressPath + "/"
	}
	return ingressPath
}

// Ingress returns a AmaltheaSession Ingress object
func (cr *AmaltheaSession) Ingress() *networkingv1.Ingress {
	ingress := cr.Spec.Ingress

	if ingress == nil {
		return nil
	}

	conflicts := findConflicts(ingress.Annotations, cr.Spec.Template.Metadata.Annotations)
	if len(conflicts) > 0 {
		log.Log.Info("Found conflicts in ingress annotations, will ignore templated conflicting annotations for ingress", "conflicting keys", conflicts)
	}
	annotations := map[string]string{}
	// NOTE: Order between the two copy calls is important to avoid overwriting ingress annotations
	maps.Copy(annotations, cr.Spec.Template.Metadata.Annotations)
	maps.Copy(annotations, cr.Spec.Ingress.Annotations)
	ing := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:        cr.Name,
			Namespace:   cr.Namespace,
			Labels:      cr.childLabels(),
			Annotations: annotations,
		},
		Spec: networkingv1.IngressSpec{
			IngressClassName: ingress.IngressClassName,
			Rules: []networkingv1.IngressRule{{
				Host: ingress.Host,
				IngressRuleValue: networkingv1.IngressRuleValue{
					HTTP: &networkingv1.HTTPIngressRuleValue{
						Paths: []networkingv1.HTTPIngressPath{{
							Path: cr.ingressPathPrefix(),
							PathType: func() *networkingv1.PathType {
								pt := networkingv1.PathTypePrefix
								return &pt
							}(),
							Backend: networkingv1.IngressBackend{
								Service: &networkingv1.IngressServiceBackend{
									Name: cr.Name,
									Port: networkingv1.ServiceBackendPort{
										Name: servicePortName,
									},
								},
							},
						}},
					},
				},
			}},
		},
	}

	if ingress.TLSSecret != nil && ingress.TLSSecret.Name != "" {
		ing.Spec.TLS = []networkingv1.IngressTLS{{
			Hosts:      []string{ingress.Host},
			SecretName: ingress.TLSSecret.Name,
		}}
	}

	// The default cluster TLS cert should be used only if the TLS secret is unset
	if ingress.TLSSecret == nil && ingress.UseDefaultClusterTLSCert {
		ing.Spec.TLS = []networkingv1.IngressTLS{{}}
	}

	// Add rule for __amalthea__/tunnel -> tunnel container
	if cr.Spec.SessionLocation == Remote {
		mainRule := &ing.Spec.Rules[0]
		mainRule.HTTP.Paths = append(mainRule.HTTP.Paths, networkingv1.HTTPIngressPath{
			Path:     cr.ingressPathPrefix() + TunnelIngressPathSuffix,
			PathType: ptr.To(networkingv1.PathTypePrefix),
			Backend: networkingv1.IngressBackend{
				Service: &networkingv1.IngressServiceBackend{
					Name: cr.Name,
					Port: networkingv1.ServiceBackendPort{
						Name: tunnelServiceName,
					},
				},
			},
		})
	}

	return ing
}

// PVC returned the desired specification for a persistent volume claim
func (cr *AmaltheaSession) PVC() v1.PersistentVolumeClaim {
	requests := v1.ResourceList{"storage": resource.MustParse("1Gi")}
	if cr.Spec.Session.Storage.Size != nil {
		requests = v1.ResourceList{"storage": *cr.Spec.Session.Storage.Size}
	}

	pvc := v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        cr.Name,
			Namespace:   cr.Namespace,
			Labels:      cr.childLabels(),
			Annotations: cr.Spec.Template.Metadata.Annotations,
		},
		Spec: v1.PersistentVolumeClaimSpec{
			AccessModes:      []v1.PersistentVolumeAccessMode{v1.ReadWriteOnce},
			Resources:        v1.VolumeResourceRequirements{Requests: requests},
			StorageClassName: cr.Spec.Session.Storage.ClassName,
		},
	}
	return pvc
}

// selectorLabels returns the labels for selecting the resources
// More info: https://kubernetes.io/docs/concepts/overview/working-with-objects/common-labels/
func selectorLabels(name string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "AmaltheaSession",
		"app.kubernetes.io/instance":   name,
		"app.kubernetes.io/part-of":    "amaltheasession-operator",
		"app.kubernetes.io/created-by": "controller-manager",
	}
}

func NewConditions() []AmaltheaSessionCondition {
	now := metav1.Now()
	return []AmaltheaSessionCondition{
		{
			Type:               AmaltheaSessionReady,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: now,
			Reason:             "SessionCreated",
			Message:            "The custom resource was created just now",
		},
		{
			Type:               AmaltheaSessionRoutingReady,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: now,
			Reason:             "SessionCreated",
			Message:            "The custom resource was created just now",
		},
	}
}

func (cr *AmaltheaSession) NeedsDeletion() bool {
	switch cr.Spec.SessionType {
	case SessionTypeNonInteractive:
		// delete if session is a job and it has been completed for longer than maxHibernatedDuration
		doneSince := cr.Status.IdleSince
		if !cr.Status.FailingSince.IsZero() &&
			!doneSince.IsZero() && cr.Status.FailingSince.Before(&doneSince) {
			doneSince = cr.Status.FailingSince
		}
		hibernatedDuration := time.Since(doneSince.Time)
		return !doneSince.IsZero() &&
			(cr.Status.State == Failed || cr.Status.State == Succeeded) &&
			hibernatedDuration > cr.Spec.Culling.MaxHibernatedDuration.Duration

	default:
		hibernatedDuration := time.Since(cr.Status.HibernatedSince.Time)
		durationIsZero := cr.Spec.Culling.MaxHibernatedDuration == metav1.Duration{}
		return cr.Status.State == Hibernated && !durationIsZero &&
			hibernatedDuration > cr.Spec.Culling.MaxHibernatedDuration.Duration
	}
}

func (cr *AmaltheaSession) GetPod(ctx context.Context, clnt client.Reader) (*v1.Pod, error) {
	logger := log.FromContext(ctx)
	if cr.Spec.SessionType == SessionTypeNonInteractive {
		selector := labels.Set{"job-name": cr.JobName()}.AsSelector()
		podList := &v1.PodList{}
		listOpts := &client.ListOptions{Namespace: cr.Namespace, LabelSelector: selector}
		if err := clnt.List(ctx, podList, listOpts); err != nil {
			logger.Info("cannot list pods for batch job", "job-name", cr.JobName(), "error", err)
			return nil, err
		}
		pod := currentJobPod(podList.Items)
		if pod == nil {
			logger.Info("No pod found for batch job", "job-name", cr.JobName())
		}
		return pod, nil
	} else {
		pod := v1.Pod{}
		podName, err := cr.PodName()
		if err != nil {
			return nil, err
		}
		key := types.NamespacedName{Name: podName, Namespace: cr.GetNamespace()}
		err = clnt.Get(ctx, key, &pod)
		if err != nil {
			return nil, err
		}
		return &pod, err
	}
}

func currentJobPod(pods []v1.Pod) *v1.Pod {
	var newest, newestActive *v1.Pod
	for _, pod := range pods {
		if newest == nil || newest.CreationTimestamp.Before(&pod.CreationTimestamp) {
			newest = &pod
		}
		if pod.Status.Phase == v1.PodSucceeded || pod.Status.Phase == v1.PodFailed {
			continue
		}
		if newestActive == nil || newestActive.CreationTimestamp.Before(&pod.CreationTimestamp) {
			newestActive = &pod
		}
	}
	if newestActive != nil {
		return newestActive
	}
	return newest
}

func (cr *AmaltheaSession) GetJob(ctx context.Context, clnt client.Client) (*batchv1.Job, error) {
	job := batchv1.Job{}
	jobName := cr.JobName()
	key := types.NamespacedName{Name: jobName, Namespace: cr.GetNamespace()}
	err := clnt.Get(ctx, key, &job)
	if err != nil {
		return nil, err
	}
	return &job, err
}

// FirstTimestamp maybe null or eventTime is null… then it is
// available, but defaulted to their "zero" values…
func eventTimestamp(ev v1.Event) time.Time {
	t := ev.EventTime.Time
	if t.IsZero() {
		t = ev.FirstTimestamp.Time
	}
	return t
}

// GetPodEvents finds all events where the pod of the given session is
// involved in. It will be sorted by timestamp
func (as *AmaltheaSession) GetPodEvents(ctx context.Context, c client.Reader) (*v1.EventList, error) {
	logger := log.FromContext(ctx)
	events := v1.EventList{}
	var podName string
	if as.Spec.SessionType == SessionTypeNonInteractive {
		pod, err := as.GetPod(ctx, c)
		if err != nil {
			return nil, err
		}
		if pod == nil {
			return nil, nil
		}
		podName = pod.Name
	} else {
		name, err := as.PodName()
		if err != nil {
			return nil, err
		}
		podName = name
	}
	logger.Info("Getting event list for pod", "pod", podName)
	err := c.List(ctx,
		&events,
		client.MatchingFields{
			"involvedObject.namespace": as.Namespace,
			"involvedObject.kind":      "Pod",
			"involvedObject.name":      podName,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("cannot get pod events: %w", err)
	} else {
		sort.Slice(events.Items, func(i, j int) bool {
			t1 := eventTimestamp(events.Items[i])
			t2 := eventTimestamp(events.Items[j])
			return t1.Before(t2)
		})
		return &events, nil
	}
}

// Returns the list of all the secrets used in this CR
func (cr *AmaltheaSession) AdoptedSecrets() v1.SecretList {
	secrets := v1.SecretList{}

	if cr.Spec.Ingress != nil && cr.Spec.Ingress.TLSSecret.isAdopted() {
		secrets.Items = append(secrets.Items, v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: cr.Namespace,
				Name:      cr.Spec.Ingress.TLSSecret.Name,
			},
		})
	}

	auth := cr.Spec.Authentication
	if auth != nil && auth.Enabled && auth.SecretRef.isAdopted() {
		secrets.Items = append(secrets.Items, v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: cr.Namespace,
				Name:      auth.SecretRef.Name,
			},
		})
	}

	if cr.Spec.Session.RemoteSecretRef != nil && cr.Spec.Session.RemoteSecretRef.isAdopted() {
		secrets.Items = append(secrets.Items, v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: cr.Namespace,
				Name:      cr.Spec.Session.RemoteSecretRef.Name,
			},
		})
	}

	for _, pv := range cr.Spec.DataSources {
		if pv.SecretRef.isAdopted() {
			secrets.Items = append(secrets.Items, v1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      pv.SecretRef.Name,
					Namespace: cr.Namespace,
				},
			})
		}
	}

	for _, codeRepo := range cr.Spec.CodeRepositories {
		if codeRepo.CloningConfigSecretRef.isAdopted() {
			secrets.Items = append(secrets.Items, v1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      codeRepo.CloningConfigSecretRef.Name,
					Namespace: cr.Namespace,
				},
			})
		}
		if codeRepo.ConfigSecretRef.isAdopted() {
			secrets.Items = append(secrets.Items, v1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      codeRepo.ConfigSecretRef.Name,
					Namespace: cr.Namespace,
				},
			})
		}
	}

	for _, imagePull := range cr.Spec.ImagePullSecrets {
		if imagePull.isAdopted() {
			secrets.Items = append(secrets.Items, v1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      imagePull.Name,
					Namespace: cr.Namespace,
				},
			})
		}
	}

	return secrets
}

// Assuming that the csi-rclone driver from https://github.com/SwissDataScienceCenter/csi-rclone
// is installed, this will generate PVCs for the data sources that have the rclone type.
func (as *AmaltheaSession) DataSources() ([]v1.PersistentVolumeClaim, []v1.Volume, []v1.VolumeMount) {
	if as.Spec.SessionLocation == Remote {
		return as.RemoteSessionDataSources()
	}
	// as.Spec.SessionLocation == Local
	return as.LocalSessionDataSources()
}

func (as *AmaltheaSession) RemoteSessionDataSources() ([]v1.PersistentVolumeClaim, []v1.Volume, []v1.VolumeMount) {
	// NOTE: we add the session secrets as mounted volumes so that the remote session controller can handle them
	pvcs := []v1.PersistentVolumeClaim{}
	vols := []v1.Volume{
		{
			Name: fmt.Sprintf("%s%s", prefix, as.Name),
			VolumeSource: v1.VolumeSource{
				Secret: &v1.SecretVolumeSource{
					SecretName:  as.InternalSecretName(),
					Optional:    ptr.To(false),
					DefaultMode: ptr.To(int32(0400)), // chmod: r-- --- ---
				},
			},
		},
	}
	volMounts := []v1.VolumeMount{
		{
			Name:      fmt.Sprintf("%s%s", prefix, as.Name),
			ReadOnly:  true,
			MountPath: common.LocalSessionSecretsPath,
		},
	}

	for ids, ds := range as.Spec.DataSources {
		// Only handle 'rclone' data sources for now
		if ds.Type != Rclone {
			continue
		}
		volName := fmt.Sprintf("%s%s-ds-%d", prefix, as.Name, ids)
		vols = append(
			vols,
			v1.Volume{
				Name: volName,
				VolumeSource: v1.VolumeSource{
					Secret: &v1.SecretVolumeSource{
						SecretName:  ds.SecretRef.Name,
						Optional:    ptr.To(false),
						DefaultMode: ptr.To(int32(0400)), // chmod: r-- --- ---
					},
				},
			},
		)
		volMounts = append(
			volMounts,
			v1.VolumeMount{
				Name:      volName,
				ReadOnly:  true,
				MountPath: path.Join(common.LocalDataConnectorPath, volName),
			},
		)
		// If there is a user secret linked to the data connector, mount it as it contains required credentials
		userSecretName := fmt.Sprintf("%s-secrets", ds.SecretRef.Name)
		volNameSecret := fmt.Sprintf("%s-secrets", volName)
		vols = append(
			vols,
			v1.Volume{
				Name: volNameSecret,
				VolumeSource: v1.VolumeSource{
					Secret: &v1.SecretVolumeSource{
						SecretName:  userSecretName,
						Optional:    ptr.To(true),
						DefaultMode: ptr.To(int32(0400)), // chmod: r-- --- ---
					},
				},
			},
		)
		volMounts = append(
			volMounts,
			v1.VolumeMount{
				Name:      volNameSecret,
				ReadOnly:  true,
				MountPath: path.Join(common.LocalDataConnectorSecretPath, volName),
			},
		)
	}
	return pvcs, vols, volMounts
}

func (as *AmaltheaSession) LocalSessionDataSources() ([]v1.PersistentVolumeClaim, []v1.Volume, []v1.VolumeMount) {
	pvcs := []v1.PersistentVolumeClaim{}
	vols := []v1.Volume{}
	volMounts := []v1.VolumeMount{}
	for ids, ds := range as.Spec.DataSources {
		pvcName := fmt.Sprintf("%s%s-ds-%d", prefix, as.Name, ids)
		switch ds.Type {
		case Rclone:
			storageClass := rcloneStorageClass
			readOnly := ds.AccessMode == v1.ReadOnlyMany
			annotations := map[string]string{}
			maps.Copy(annotations, as.Spec.Template.Metadata.Annotations)
			annotations[rcloneStorageSecretNameAnnotation] = ds.SecretRef.Name
			pvcs = append(
				pvcs,
				v1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:        pvcName,
						Namespace:   as.Namespace,
						Annotations: annotations,
						Labels:      as.childLabels(),
					},
					Spec: v1.PersistentVolumeClaimSpec{
						AccessModes: []v1.PersistentVolumeAccessMode{ds.AccessMode},
						Resources: v1.VolumeResourceRequirements{
							Requests: v1.ResourceList{
								v1.ResourceStorage: rcloneDefaultStorage,
							},
						},
						StorageClassName: &storageClass,
					},
				},
			)
			vols = append(
				vols,
				v1.Volume{
					Name: pvcName,
					VolumeSource: v1.VolumeSource{
						PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
							ClaimName: pvcName,
							ReadOnly:  readOnly,
						},
					},
				},
			)
			volMounts = append(
				volMounts,
				v1.VolumeMount{
					Name:      pvcName,
					ReadOnly:  readOnly,
					MountPath: ds.MountPath,
				},
			)
		default:
			continue
		}
	}
	return pvcs, vols, volMounts
}

func getStorageClass() string {
	sc := os.Getenv("RCLONE_STORAGE_CLASS")
	if sc == "" {
		sc = "csi-rclone-secret-annotation"
	}
	return sc
}

func getSidecarsImage() string {
	sc := os.Getenv("SIDECARS_IMAGE")
	if sc == "" {
		sc = "renku/sidecars:latest"
	}
	return sc
}

func getAuthproxyImage() string {
	img := os.Getenv("OAUTH2_PROXY_IMAGE")
	if img == "" {
		img = "quay.io/oauth2-proxy/oauth2-proxy:v7.6.0"
	}
	return img
}

func getUseNoneSameSiteSessionCookie() bool {
	return strings.ToLower(os.Getenv("USE_NONE_SAME_SITE_SESSION_COOKIE")) == "true"
}

func getHttpsSessionIngress() bool {
	return strings.ToLower(os.Getenv("HTTPS_SESSION_INGRESS")) == "true"
}

// InternalSecretName returns the name of the secret that is a child
// of the AmaltheaSession CR, as opposed to all other adopted secrets that
// are not children of the AmaltheaSession CR and are created by the creator of each AmaltheaSession CR.
// This secret is both created and deleted by Amalthea.
func (as *AmaltheaSession) InternalSecretName() string {
	return fmt.Sprintf("%s---internal", as.Name)
}

// The secret created by this method may contain secrets for two purposes:
//  1. If the type of authentication is 'oidc' then the secret with OAuth
//     configuration created by the creator of the AmaltheaSession CR will be in
//     a format acceptable to oauth2proxy. With the 'oidc' method we do not have to expose
//     the oauth2proxy configuration API in the format of the secret we expect from users.
//     We define our own API - specific only to OIDC and limited strictly to fields we need.
//  2. If the session location is 'remote' then the secret is populated with a value used
//     to authenticate remote tunnel connections
//
// The secret will contain either, both or none of these configurations depending
// on the configuration of the Amalthea session.
func (as *AmaltheaSession) Secret() v1.Secret {
	secret := v1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        as.InternalSecretName(),
			Namespace:   as.Namespace,
			Labels:      as.childLabels(),
			Annotations: as.Spec.Template.Metadata.Annotations,
		},
		StringData: map[string]string{},
	}

	if as.Spec.SessionLocation == Remote {
		// Secret used to secure the tunnel for remote sessions
		tunnelSecret, err := makeTunnelSecret(16)
		if err != nil {
			panic(err)
		}
		secret.StringData["wstunnel_secret"] = tunnelSecret

		// Add the Datasources Specifications so that the proxy container can write them out to the HPC cluster
		for ids, ds := range as.Spec.DataSources {
			var content []byte
			content, err = json.Marshal(ds)
			if err != nil {
				panic(err)
			}
			secret.StringData[fmt.Sprintf("%s%s-ds-%d", prefix, as.Name, ids)] = string(content)
		}
	}

	// Add the 'oidc' configuration if requested
	if as.Spec.Authentication != nil && as.Spec.Authentication.Type == Oidc {
		pathPrefix := as.ingressPathPrefix()
		sessionURL := as.GetURL()
		pathPrefixURL := url.URL{Host: sessionURL.Host, Path: pathPrefix, Scheme: sessionURL.Scheme}
		cookieSecret := make([]byte, 32)
		_, err := rand.Read(cookieSecret)
		if err != nil {
			// NOTE: Read cannot panic except for on legacy Linux systems
			// See: https://pkg.go.dev/crypto/rand#Read
			panic(err)
		}
		oldConfigLines := []string{
			"session_cookie_minimal = true",
			"skip_provider_button = true",
			fmt.Sprintf("redirect_url = \"%s\"", pathPrefixURL.JoinPath("oauth2/callback").String()),
			fmt.Sprintf("cookie_path = \"%s\"", pathPrefix),
			fmt.Sprintf("proxy_prefix = \"%soauth2\"", pathPrefix),
			"authenticated_emails_file = \"/authorized_emails\"",
			fmt.Sprintf("cookie_secret = \"%s\"", base64.URLEncoding.EncodeToString(cookieSecret)),
		}
		upstreamPort := secondProxyPort
		upstreamConfig := map[string]any{
			"upstreams": []map[string]any{
				{
					"id":                    "amalthea-upstream",
					"path":                  pathPrefix,
					"uri":                   fmt.Sprintf("http://127.0.0.1:%d", upstreamPort),
					"insecureSkipTLSVerify": true,
					"passHostHeader":        true,
					"proxyWebSockets":       true,
				},
			},
		}
		newConfig := map[string]any{
			"providers": []map[string]any{
				{
					"clientID":     "${OIDC_CLIENT_ID}",
					"clientSecret": "${OIDC_CLIENT_SECRET}",
					"id":           "amalthea-oidc",
					"provider":     "oidc",
					"oidcConfig": map[string]any{
						"insecureSkipNonce":            false,
						"issuerURL":                    "${OIDC_ISSUER_URL}",
						"insecureAllowUnverifiedEmail": "${ALLOW_UNVERIFIED_EMAILS}",
						"emailClaim":                   "email",
						"audienceClaims":               []string{"aud"},
					},
				},
			},
			"server": map[string]string{
				"bindAddress": fmt.Sprintf("0.0.0.0:%d", authenticatedPort),
			},
			"upstreamConfig": upstreamConfig,
		}
		newConfigStr, err := yaml.Marshal(newConfig)
		if err != nil {
			panic(err)
		}

		secret.StringData["oauth2-proxy-alpha-config.yaml"] = string(newConfigStr)
		secret.StringData["oauth2-proxy-config.yaml"] = strings.Join(oldConfigLines, "\n")
	}

	return secret
}

func makeTunnelSecret(length int) (string, error) {
	b := make([]byte, length)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// sessionContainer returns the main session container
func (cr *AmaltheaSession) sessionContainer(volumeMounts []v1.VolumeMount, cfg config.AmaltheaSessionConfiguration) v1.Container {
	if cr.Spec.SessionLocation == Remote {
		return cr.sessionContainerRemote(volumeMounts)
	}
	// cr.Spec.SessionLocation == Local
	return cr.sessionContainerLocal(volumeMounts, cfg)
}

// sessionContainer returns the main session container
func (cr *AmaltheaSession) sessionContainerLocal(volumeMounts []v1.VolumeMount, cfg config.AmaltheaSessionConfiguration) v1.Container {
	session := cr.Spec.Session
	// Rewrite image if no pull secrets are configured
	image := session.Image
	if len(cr.Spec.ImagePullSecrets) == 0 && cfg.ImageFieldRewriter != nil {
		newImage, err := cfg.ImageFieldRewriter.Rewrite(image)
		if err != nil {
			log.Log.Error(
				err,
				"Error rewriting image, using original value",
				"image",
				session.Image,
			)
		} else {
			image = newImage
		}
	}
	// NOTE: ports on a container are for information purposes only, so they are removed because the port specified
	// in the CR can point to either the session container or another container.
	sessionContainer := v1.Container{
		Image:                    image,
		Name:                     SessionContainerName,
		ImagePullPolicy:          cr.Spec.Session.ImagePullPolicy,
		Args:                     session.Args,
		Command:                  session.Command,
		Env:                      session.Env,
		Resources:                session.Resources,
		VolumeMounts:             volumeMounts,
		TerminationMessagePath:   "/dev/termination-log",
		TerminationMessagePolicy: v1.TerminationMessageReadFile,
		WorkingDir:               cr.Spec.Session.WorkingDir,
	}
	// Assign a readiness probe to the session container
	switch cr.Spec.Session.ReadinessProbe.Type {
	case HTTP:
		sessionContainer.ReadinessProbe = &v1.Probe{
			ProbeHandler: v1.ProbeHandler{
				HTTPGet: &v1.HTTPGetAction{
					Port: intstr.FromInt32(cr.Spec.Session.Port),
					Path: cr.Spec.Session.URLPath,
				},
			},
			SuccessThreshold:    5,
			PeriodSeconds:       5,
			InitialDelaySeconds: 10,
		}
	case TCP:
		sessionContainer.ReadinessProbe = &v1.Probe{
			ProbeHandler: v1.ProbeHandler{
				TCPSocket: &v1.TCPSocketAction{
					Port: intstr.FromInt32(cr.Spec.Session.Port),
				},
			},
			SuccessThreshold:    5,
			PeriodSeconds:       5,
			InitialDelaySeconds: 10,
		}
	}
	// Assign security context
	securityContext := &v1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		RunAsNonRoot:             ptr.To(true),
		RunAsUser:                ptr.To(session.RunAsUser),
		RunAsGroup:               ptr.To(session.RunAsGroup),
		Capabilities: &v1.Capabilities{
			Drop: []v1.Capability{"ALL"},
		},
	}
	if session.RunAsUser == 0 {
		securityContext.RunAsNonRoot = ptr.To(false)
	}
	sessionContainer.SecurityContext = securityContext

	return sessionContainer
}

func (cr *AmaltheaSession) sessionContainerRemote(volumeMounts []v1.VolumeMount) v1.Container {
	session := cr.Spec.Session
	// Prepend "USER_ENV_" to the user-defined environment variables
	env := make([]v1.EnvVar, 0, len(session.Env))
	for i, item := range session.Env {
		env = append(env, *item.DeepCopy())
		if strings.HasPrefix(env[i].Name, "RENKU_") || strings.HasPrefix(env[i].Name, "RSC_") {
			continue
		}
		env[i].Name = fmt.Sprintf("USER_ENV_%s", env[i].Name)
	}
	sessionContainer := v1.Container{
		Image: sidecarsImage,
		Name:  SessionContainerName,
		SecurityContext: &v1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			RunAsNonRoot:             ptr.To(true),
			Capabilities: &v1.Capabilities{
				Drop: []v1.Capability{"ALL"},
			},
		},
		Args: []string{
			"remote-session-controller",
			"run",
		},
		Env: env,
		Resources: v1.ResourceRequirements{
			Requests: v1.ResourceList{
				"memory": resource.MustParse("64Mi"),
				"cpu":    resource.MustParse("100m"),
			},
			Limits: v1.ResourceList{
				"memory": resource.MustParse("64Mi"),
				// NOTE: Cpu limit not set on purpose
				// Without cpu limit if there is spare you can go over the request
				// If there is no spare cpu then all things get throttled relative to their request
				// With cpu limits you get throttled when you go over the request always, even with spare capacity
			},
		},
		VolumeMounts:             volumeMounts,
		TerminationMessagePath:   "/dev/termination-log",
		TerminationMessagePolicy: v1.TerminationMessageReadFile,
		Ports: []v1.ContainerPort{
			{
				Name:          servicePortName,
				ContainerPort: RemoteSessionControllerPort,
			},
		},
	}

	sessionContainer.Env = append(
		sessionContainer.Env,
		v1.EnvVar{
			Name:  "REMOTE_SESSION_IMAGE",
			Value: cr.Spec.Session.Image,
		},
		v1.EnvVar{
			Name:  "RSC_SERVER_PORT",
			Value: fmt.Sprintf("%d", RemoteSessionControllerPort),
		},
		v1.EnvVar{
			Name:  "RSC_SESSION_PORT",
			Value: fmt.Sprintf("%d", cr.Spec.Session.Port),
		},
		v1.EnvVar{
			Name:  "RSC_SESSION_URL_PATH",
			Value: cr.Spec.Session.URLPath,
		},
		v1.EnvVar{
			Name:  "RSC_READINESS_PROBE_TYPE",
			Value: string(cr.Spec.Session.ReadinessProbe.Type),
		},
	)

	resources := session.Resources

	var cpuValue, memoryValue, gpuValue string

	if q := resourceValue(resources, v1.ResourceCPU); !q.IsZero() {
		cpuValue = strconv.FormatInt(q.Value(), 10)
	}
	if q := resourceValue(resources, v1.ResourceMemory); !q.IsZero() {
		memoryValue = strconv.FormatInt(q.Value()/oneMebiByte, 10)
	}
	if q := resourceValue(resources, v1.ResourceName("nvidia.com/gpu")); !q.IsZero() {
		gpuValue = strconv.FormatInt(q.Value(), 10)
	}

	sessionContainer.Env = append(
		sessionContainer.Env,
		v1.EnvVar{Name: "RSC_SESSION_CPU", Value: cpuValue},
		v1.EnvVar{Name: "RSC_SESSION_MEMORY", Value: memoryValue},
		v1.EnvVar{Name: "RSC_SESSION_GPUS", Value: gpuValue},
	)

	if session.RemoteSecretRef != nil {
		sessionContainer.EnvFrom = append(sessionContainer.EnvFrom, v1.EnvFromSource{
			// This secret contains the configuration for the remote session controller
			SecretRef: &v1.SecretEnvSource{
				LocalObjectReference: v1.LocalObjectReference{Name: session.RemoteSecretRef.Name},
			},
		})
	}

	sessionContainer.LivenessProbe = &v1.Probe{
		ProbeHandler: v1.ProbeHandler{
			HTTPGet: &v1.HTTPGetAction{
				Port: intstr.FromInt32(RemoteSessionControllerPort),
				Path: "/live",
			},
		},
		PeriodSeconds:       1,
		InitialDelaySeconds: 10,
	}
	sessionContainer.ReadinessProbe = &v1.Probe{
		ProbeHandler: v1.ProbeHandler{
			HTTPGet: &v1.HTTPGetAction{
				Port: intstr.FromInt32(RemoteSessionControllerPort),
				Path: "/ready",
			},
		},
		SuccessThreshold:    5,
		PeriodSeconds:       5,
		InitialDelaySeconds: 10,
	}

	return sessionContainer
}

// resourceValue returns q[name] from Requests, falling back to Limits
// (what the node actually reserves), or zero when neither is set.
func resourceValue(res v1.ResourceRequirements, name v1.ResourceName) resource.Quantity {
	if q, ok := res.Requests[name]; ok && !q.IsZero() {
		return q
	}
	if q, ok := res.Limits[name]; ok && !q.IsZero() {
		return q
	}
	return resource.Quantity{}
}

// tunnelContainer returns the tunnel container for remote sessions
func (cr *AmaltheaSession) tunnelContainer() v1.Container {
	tunnelContainer := v1.Container{
		Image: sidecarsImage,
		Name:  tunnelContainerName,
		SecurityContext: &v1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			RunAsNonRoot:             ptr.To(true),
			Capabilities: &v1.Capabilities{
				Drop: []v1.Capability{"ALL"},
			},
		},
		Args: []string{
			"tunnel",
			"listen",
		},
		Env: []v1.EnvVar{
			{Name: "WSTUNNEL_PORT", Value: fmt.Sprintf("%d", TunnelPort)},
			// wstunnel otherwise starts one worker thread per CPU it can see, and each costs memory:
			// ~70Mi on an 8-CPU node against this container's 64Mi limit, which is what OOMKills it.
			{Name: "WSTUNNEL_WORKER_THREADS", Value: "2"},
			{
				Name: "WSTUNNEL_SECRET",
				ValueFrom: ptr.To(v1.EnvVarSource{
					SecretKeyRef: ptr.To(v1.SecretKeySelector{
						LocalObjectReference: v1.LocalObjectReference{Name: cr.InternalSecretName()},
						Key:                  "wstunnel_secret",
					}),
				}),
			},
		},
		Resources: v1.ResourceRequirements{
			Requests: v1.ResourceList{
				"memory": resource.MustParse("64Mi"),
				"cpu":    resource.MustParse("100m"),
			},
			Limits: v1.ResourceList{
				"memory": resource.MustParse("64Mi"),
				// NOTE: Cpu limit not set on purpose
				// Without cpu limit if there is spare you can go over the request
				// If there is no spare cpu then all things get throttled relative to their request
				// With cpu limits you get throttled when you go over the request always, even with spare capacity
			},
		},
		Ports: []v1.ContainerPort{
			{
				Name:          tunnelServiceName,
				ContainerPort: TunnelPort,
			},
		},
		// TODO: implement an HTTP probe on the tunnel command
		ReadinessProbe: &v1.Probe{
			ProbeHandler: v1.ProbeHandler{
				TCPSocket: &v1.TCPSocketAction{
					Port: intstr.FromInt32(TunnelPort),
				},
			},
			SuccessThreshold:    3,
			PeriodSeconds:       1,
			InitialDelaySeconds: 5,
		},
	}

	return tunnelContainer
}

// findConflicst will return all the keys from source that can be found in destination.
func findConflicts(destination, source map[string]string) []string {
	conflicts := []string{}
	for srcKey := range source {
		_, found := destination[srcKey]
		if found {
			conflicts = append(conflicts, srcKey)
		}
	}
	return conflicts
}

// Creates a map of labels from the given session spec. A new allocated map is returned.
func (cr *AmaltheaSession) childLabels() map[string]string {
	sessionLabels := map[string]string{}
	maps.Copy(sessionLabels, cr.Spec.Template.Metadata.Labels)
	selectorLabels := selectorLabels(cr.Name)
	conflicts := findConflicts(sessionLabels, selectorLabels)
	if len(conflicts) > 0 {
		log.Log.Info(
			"Found conflicts in template labels and selector labels, the selector labels will take precedence",
			"template labels",
			sessionLabels,
			"selector labels",
			selectorLabels,
			"conflicting keys",
			conflicts,
		)
	}
	// NOTE: stuff from selectorLabels will overwrite conflicts in labels (if there are any)
	// This is the desired behaviour, we do not want to overwrite the selector labels.
	maps.Copy(sessionLabels, selectorLabels)
	return sessionLabels
}
