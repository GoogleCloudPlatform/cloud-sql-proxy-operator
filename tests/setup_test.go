// Copyright 2022 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package tests holds testcases for the end-to-end tests using Google Cloud
// Platform GKE and Cloud SQL.
package tests

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/cloud-sql-proxy-operator/internal/controller"
	"github.com/GoogleCloudPlatform/cloud-sql-proxy-operator/internal/testhelpers"
	"github.com/GoogleCloudPlatform/cloud-sql-proxy-operator/internal/workload"
	"github.com/go-logr/logr"
	"go.uber.org/zap/zapcore"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

var (
	// logger is the test Logger used by the testintegration tests and server.
	logger = zap.New(zap.UseFlagOptions(&zap.Options{
		Development: true,
		TimeEncoder: zapcore.RFC3339TimeEncoder,
	}))

	// These vars hold state initialized by SetupTests.
	publicClient        client.Client
	privateClient       client.Client
	publicK8sClientSet  *kubernetes.Clientset
	privateK8sClientSet *kubernetes.Clientset
	infra               testInfra
	proxyImageURL       string
	operatorURL         string
	sqlAdminAPIEndpoint string
)

func newPrivatePostgresClient(ns string) *testhelpers.TestCaseClient {
	return newTestClient(ns, infra.Private.Postgres, privateClient)
}
func newPublicPostgresClient(ns string) *testhelpers.TestCaseClient {
	return newTestClient(ns, infra.Public.Postgres, publicClient)
}
func newPublicMySQLClient(ns string) *testhelpers.TestCaseClient {
	return newTestClient(ns, infra.Public.MySQL, publicClient)
}
func newPublicMSSQLClient(ns string) *testhelpers.TestCaseClient {
	return newTestClient(ns, infra.Public.MSSQL, publicClient)
}

func newTestClient(ns string, db testDatabase, c client.Client) *testhelpers.TestCaseClient {
	return &testhelpers.TestCaseClient{
		Client:              c,
		Namespace:           testhelpers.NewNamespaceName(ns),
		ConnectionString:    db.InstanceConnectionString,
		DBRootUsername:      db.RootUser,
		DBRootPassword:      db.RootPassword,
		DBName:              db.DBName,
		ProxyImageURL:       proxyImageURL,
		SQLAdminAPIEndpoint: sqlAdminAPIEndpoint,
	}
}

// testContext returns a background context that includes appropriate Logging configuration.
func testContext() context.Context {
	return logr.NewContext(context.Background(), logger)
}

func loadValue(envVar, fromFile, defaultValue string) string {
	envValue, isset := os.LookupEnv(envVar)
	if isset && envValue != "" {
		return strings.Trim(envValue, "\r\n \t")
	}

	if fromFile == "" {
		return defaultValue
	}

	bytes, err := os.ReadFile(fromFile)
	if err != nil {
		return defaultValue
	}

	return strings.Trim(string(bytes), "\r\n \t")
}

func setupTests() (func(), error) {
	ctx, cancelFunc := context.WithCancel(testContext())

	// Cancel the context when teardown is called.
	teardownFunc := func() {
		logger.Info("Shutting down...")
		cancelFunc()
	}

	// Read e2e test configuration
	proxyImageURL = loadValue("PROXY_IMAGE_URL", "../bin/last-local-proxy-url.txt", workload.DefaultProxyImage)
	operatorURL = loadValue("OPERATOR_IMAGE_URL", "../bin/last-gcloud-operator-url.txt", "operator:latest")
	sqlAdminAPIEndpoint = loadValue("SQL_ADMIN_API_ENDPOINT", "", loadValue("RUNNER_ADMIN_API_URL", "", ""))
	testInfraPath := loadValue("TEST_INFRA_JSON", "", "../bin/testinfra.json")
	ti, err := loadTestInfra(testInfraPath)
	if err != nil {
		return teardownFunc, err
	}
	infra = ti

	publicClient, publicK8sClientSet, err = setupKubernetesClient(infra.Public)
	if err != nil {
		return teardownFunc, fmt.Errorf("public k8s client: %w", err)
	}
	privateClient, privateK8sClientSet, err = setupKubernetesClient(infra.Private)
	if err != nil {
		return teardownFunc, fmt.Errorf("private k8s client: %w", err)
	}
	if err := waitForAndTailOperatorPods(ctx, publicClient, publicK8sClientSet); err != nil {
		return teardownFunc, fmt.Errorf("public operator pods: %w", err)
	}
	if err := waitForAndTailOperatorPods(ctx, privateClient, privateK8sClientSet); err != nil {
		return teardownFunc, fmt.Errorf("private operator pods: %w", err)
	}

	return teardownFunc, nil
}

func setupKubernetesClient(ti testEnvironment) (client.Client, *kubernetes.Clientset, error) {
	// Build the kubernetes client
	config, err := clientcmd.BuildConfigFromFlags("", ti.Kubeconfig)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to build kubernetes client for config %s, %v", ti.Kubeconfig, err)
	}
	config.RateLimiter = nil
	k8sCS, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to setup e2e kubernetes client %v", err)
	}
	s := scheme.Scheme
	controller.InitScheme(s)

	c, err := client.New(config, client.Options{Scheme: s})
	if err != nil {
		return nil, nil, fmt.Errorf("unable to initialize kubernetes client %v", err)
	}
	if c == nil {
		return nil, nil, fmt.Errorf("kubernetes client was empty after initialization")
	}
	return c, k8sCS, nil
}

func waitForAndTailOperatorPods(ctx context.Context, c client.Client, k8sCS *kubernetes.Clientset) error {

	// Check that the e2e k8s cluster is the operator that was last built from
	// this working directory.
	d, err := waitForCorrectOperatorPods(ctx, c)

	if err != nil {
		return fmt.Errorf("unable to find manager deployment %v", err)
	}

	// Start the goroutines to tail the logs from the operator deployment. This
	// prints the operator output in line with the test output so it's easier
	// for the developer to follow.
	podList, err := testhelpers.ListPods(ctx, c, d.GetNamespace(), d.Spec.Selector)
	if err != nil {
		return fmt.Errorf("unable to find manager deployment %v", err)
	}
	tailPods(ctx, k8sCS, podList)

	logger.Info("Setup complete. K8s cluster is running.")

	return nil
}

func waitForCorrectOperatorPods(ctx context.Context, c client.Client) (*appsv1.Deployment, error) {
	deployment := &appsv1.Deployment{}
	managerDeploymentKey := client.ObjectKey{Namespace: "cloud-sql-proxy-operator-system", Name: "cloud-sql-proxy-operator-controller-manager"}
	err := testhelpers.RetryUntilSuccess(12, testhelpers.DefaultRetryInterval, func() error {
		// Fetch the deployment
		err := c.Get(ctx, managerDeploymentKey, deployment)
		if err != nil {
			return err
		}

		// If it isn't ready, return error and retry
		if deployment.Status.ReadyReplicas == 0 {
			return errors.New("deployment exists but 0 replicas are ready")
		}

		// Check that pods are running the right version
		// of the image. Sometimes deployments can take some time to roll out, and pods
		// will be running a different version.
		pods, err := testhelpers.ListPods(ctx, c, deployment.GetNamespace(), deployment.Spec.Selector)
		if err != nil {
			return fmt.Errorf("can't list manager deployment pods, %v", err)
		}
		for i := 0; i < len(pods.Items); i++ {
			var notReady bool
			for j := 0; j < len(pods.Items[i].Status.Conditions); j++ {
				if pods.Items[i].Status.Conditions[j].Type == "Ready" && pods.Items[i].Status.Conditions[j].Status == "False" {
					notReady = true
				}
			}
			if notReady {
				continue
			}
			for j := 0; j < len(pods.Items[i].Spec.Containers); j++ {
				c := pods.Items[i].Spec.Containers[j]
				if c.Name == "manager" {
					if !strings.Contains(c.Image, operatorURL) {
						return fmt.Errorf("Pod image was %s, expected %s", c.Image, operatorURL)
					}
				}
			}
		}

		return nil // OK to continue.
	})
	if err != nil {
		return nil, err
	}
	return deployment, nil
}

func tailPods(ctx context.Context, k8sCS *kubernetes.Clientset, podlist *corev1.PodList) {
	for _, item := range podlist.Items {
		go tailPod(ctx, k8sCS, item)
	}
}

func tailPod(ctx context.Context, k8sCS *kubernetes.Clientset, pod corev1.Pod) {

	var since int64 = 10
	var rs, err = k8sCS.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
		Container:    "manager",
		Follow:       true,
		SinceSeconds: &since,
		Timestamps:   true,
	}).Stream(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	defer rs.Close()

	sc := bufio.NewScanner(rs)

	for sc.Scan() {
		txt := sc.Text()
		if i := strings.Index(txt, "ERROR"); i > -1 {
			logger.Error(fmt.Errorf("OPER: %s", txt[i+6:]), "", "pod", pod.Name)
		} else if i := strings.Index(txt, "INFO"); i > -1 {
			logger.Info(fmt.Sprintf("OPER: %s", txt[i+4:]), "pod", pod.Name)
		} else if i := strings.Index(txt, "DEBUG"); i > -1 {
			logger.Info(fmt.Sprintf("OPER-dbg: %s", txt[i+5:]), "pod", pod.Name)
		} else {
			logger.Info(fmt.Sprintf("OPER: %s", txt), "pod", pod.Name)
		}
	}

}

// testSetupLoger implements TestLogger
type testSetupLogger struct {
	logr.Logger
}

func (l *testSetupLogger) Logf(format string, args ...interface{}) {
	l.Info(fmt.Sprintf(format, args...))
}
func (l *testSetupLogger) Helper() {}

type testDatabase struct {
	InstanceConnectionString string `json:"instance,omitempty"`
	DBName                   string `json:"dbName,omitempty"`
	RootUser                 string `json:"rootUser,omitempty"`
	RootPassword             string `json:"rootPassword,omitempty"`
}

type testInfra struct {
	Public  testEnvironment `json:"public"`
	Private testEnvironment `json:"private"`
}

type testEnvironment struct {
	Postgres   testDatabase `json:"postgres,omitempty"`
	MySQL      testDatabase `json:"mysql,omitempty"`
	MSSQL      testDatabase `json:"mssql,omitempty"`
	Kubeconfig string       `json:"kubeconfig,omitempty"`
}

func loadTestInfra(testInfraJSON string) (testInfra, error) {
	result := testInfra{}
	bytes, err := os.ReadFile(testInfraJSON)
	if err != nil {
		return result, err
	}

	err = json.Unmarshal(bytes, &result)
	if err != nil {
		return result, err
	}

	return result, nil
}

func logPodDiagnostics(ctx context.Context, t *testing.T, c client.Client, k8sCS *kubernetes.Clientset, ns string, selector *metav1.LabelSelector) {
	t.Helper()
	pods, err := testhelpers.ListPods(ctx, c, ns, selector)
	if err != nil {
		t.Logf("diagnostics: failed to list pods in %s: %v", ns, err)
		return
	}
	var tailLines int64 = 100
	for _, pod := range pods.Items {
		t.Logf("diagnostics: pod %s/%s phase=%s conditions=%+v initStatuses=%+v containerStatuses=%+v",
			pod.Namespace, pod.Name, pod.Status.Phase, pod.Status.Conditions,
			pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses)
		containers := append([]corev1.Container{}, pod.Spec.InitContainers...)
		containers = append(containers, pod.Spec.Containers...)
		for _, ctr := range containers {
			stream, logErr := k8sCS.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
				Container: ctr.Name,
				TailLines: &tailLines,
			}).Stream(ctx)
			if logErr != nil {
				t.Logf("diagnostics: pod %s/%s container %s logs error: %v", pod.Namespace, pod.Name, ctr.Name, logErr)
				continue
			}
			out, readErr := io.ReadAll(stream)
			_ = stream.Close()
			if readErr != nil {
				t.Logf("diagnostics: pod %s/%s container %s read logs error: %v", pod.Namespace, pod.Name, ctr.Name, readErr)
				continue
			}
			t.Logf("diagnostics: pod %s/%s container %s logs:\n%s", pod.Namespace, pod.Name, ctr.Name, string(out))
		}
	}
}
