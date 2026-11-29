//go:build e2e

/*
 * Licensed to the Apache Software Foundation (ASF) under one
 * or more contributor license agreements.  See the NOTICE file
 * distributed with this work for additional information
 * regarding copyright ownership.  The ASF licenses this file
 * to you under the Apache License, Version 2.0 (the
 * "License"); you may not use this file except in compliance
 * with the License.  You may obtain a copy of the License at
 *
 *   http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing,
 * software distributed under the License is distributed on an
 * "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
 * KIND, either express or implied.  See the License for the
 * specific language governing permissions and limitations
 * under the License.
 */

// Package e2e contains end-to-end tests that run against a live Kubernetes
// cluster whose cloud-controller-manager talks to a CloudStack management
// server (normally the simulator brought up by hack/e2e/up.sh).
//
// Configuration comes from the environment:
//
//	KUBECONFIG     kubeconfig of the cluster under test
//	CS_API_URL     CloudStack API endpoint (as reachable from the test process)
//	CS_API_KEY     CloudStack API key
//	CS_SECRET_KEY  CloudStack secret key
//	CS_PROJECT_ID  optional project scoping (set for the VPC phase)
//
// When any required variable is missing, the tests skip.
package e2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apache/cloudstack-go/v2/cloudstack"
	"github.com/blang/semver/v4"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	lbSyncTimeout  = 3 * time.Minute
	lbSyncInterval = 3 * time.Second

	nodeSyncTimeout  = 3 * time.Minute
	nodeSyncInterval = 2 * time.Second

	// resyncAnnotation is changed by ResyncAndWait to make the service controller sync a Service
	// again. The CCM ignores it.
	resyncAnnotation = "e2e.cloudstack.apache.org/resync"

	// stickinessPolicyMarker is the description the CCM gives the stickiness policies it creates.
	stickinessPolicyMarker = "Managed by the CloudStack Kubernetes Provider"
)

// Framework bundles the clients and helpers shared by all e2e tests.
type Framework struct {
	T         *testing.T
	K8s       kubernetes.Interface
	CS        *cloudstack.CloudStackClient
	Namespace string
	ProjectID string
	Version   semver.Version
}

// NewFramework builds clients from the environment, skipping the test when
// the environment is not configured. It creates a per-test namespace that is
// deleted on cleanup.
func NewFramework(t *testing.T) *Framework {
	t.Helper()

	apiURL := os.Getenv("CS_API_URL")
	apiKey := os.Getenv("CS_API_KEY")
	secretKey := os.Getenv("CS_SECRET_KEY")
	if apiURL == "" || apiKey == "" || secretKey == "" {
		t.Skip("CS_API_URL/CS_API_KEY/CS_SECRET_KEY not set; skipping e2e test")
	}

	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		t.Skip("KUBECONFIG not set; skipping e2e test")
	}
	restCfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		t.Fatalf("building kubeconfig: %v", err)
	}
	k8s, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		t.Fatalf("building kubernetes client: %v", err)
	}

	verifySSL := true
	if noVerify, err := strconv.ParseBool(os.Getenv("CS_SSL_NO_VERIFY")); err == nil {
		verifySSL = !noVerify
	}
	cs := cloudstack.NewAsyncClient(apiURL, apiKey, secretKey, verifySSL)

	f := &Framework{
		T:         t,
		K8s:       k8s,
		CS:        cs,
		ProjectID: os.Getenv("CS_PROJECT_ID"),
	}
	f.Version = f.managementServerVersion()
	f.Namespace = f.createNamespace()
	return f
}

func (f *Framework) managementServerVersion() semver.Version {
	f.T.Helper()
	resp, err := f.CS.Management.ListManagementServersMetrics(
		f.CS.Management.NewListManagementServersMetricsParams())
	if err != nil {
		f.T.Fatalf("listing management servers: %v", err)
	}
	if resp.Count == 0 {
		f.T.Fatal("no management servers found")
	}
	raw := majorMinorPatch(resp.ManagementServersMetrics[0].Version)
	v, err := semver.ParseTolerant(raw)
	if err != nil {
		f.T.Fatalf("parsing management server version %q: %v", raw, err)
	}
	return v
}

// majorMinorPatch trims a CloudStack version such as "4.22.1.0" to its first
// three components without panicking on a shorter string.
func majorMinorPatch(version string) string {
	parts := strings.Split(version, ".")
	if len(parts) > 3 {
		parts = parts[:3]
	}
	return strings.Join(parts, ".")
}

func (f *Framework) createNamespace() string {
	f.T.Helper()
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		f.T.Fatalf("generating namespace suffix: %v", err)
	}
	name := "ccm-e2e-" + hex.EncodeToString(buf)
	_, err := f.K8s.CoreV1().Namespaces().Create(context.Background(),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
	if err != nil {
		f.T.Fatalf("creating namespace %s: %v", name, err)
	}
	f.T.Cleanup(func() {
		err := f.K8s.CoreV1().Namespaces().Delete(
			context.Background(), name, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			// Deletion is asynchronous and the namespace is reaped regardless, so this only warns.
			f.T.Logf("warning: deleting namespace %s: %v", name, err)
		}
	})
	return name
}

// Eventually polls cond until it returns true or the timeout elapses.
func (f *Framework) Eventually(timeout, interval time.Duration, desc string, cond func() (bool, error)) {
	f.T.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		ok, err := cond()
		lastErr = err
		if ok {
			return
		}
		time.Sleep(interval)
	}
	if lastErr != nil {
		f.T.Fatalf("timed out after %s waiting for %s; last error: %v", timeout, desc, lastErr)
	}
	f.T.Fatalf("timed out after %s waiting for %s; the condition was evaluated "+
		"without error but never became true", timeout, desc)
}

// CreateLBService creates a LoadBalancer service in the test namespace and
// registers cleanup that deletes it and waits for the CloudStack rules to
// disappear, failing the test if they do not. Later tests share this
// simulator and its public IP pool, so a leaked rule has to be reported here
// rather than left to surface as an unrelated failure downstream.
func (f *Framework) CreateLBService(mutate func(*corev1.Service)) *corev1.Service {
	f.T.Helper()
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "e2e",
			Namespace: f.Namespace,
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeLoadBalancer,
			Selector: map[string]string{"app": "e2e"},
			Ports: []corev1.ServicePort{
				{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP},
			},
		},
	}
	if mutate != nil {
		mutate(svc)
	}
	created, err := f.K8s.CoreV1().Services(f.Namespace).Create(
		context.Background(), svc, metav1.CreateOptions{})
	if err != nil {
		f.T.Fatalf("creating service: %v", err)
	}
	f.T.Cleanup(func() { f.DeleteServiceAndWait(created) })
	return created
}

// DeleteServiceAndWait deletes the service if it still exists, then waits for
// its CloudStack load balancer rules to be cleaned up and its public IP to be
// released. The wait runs even when the service was already gone, because the
// Kubernetes object and the CloudStack rules are torn down asynchronously.
func (f *Framework) DeleteServiceAndWait(svc *corev1.Service) {
	f.T.Helper()
	ingressIP := f.serviceIngressIP(svc)

	err := f.K8s.CoreV1().Services(svc.Namespace).Delete(
		context.Background(), svc.Name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		f.T.Fatalf("deleting service %s/%s: %v", svc.Namespace, svc.Name, err)
	}

	if !f.waitForLBRulesGone(defaultLoadBalancerName(svc)) {
		return
	}
	f.settlePublicIP(ingressIP, svc)
}

// waitForLBRulesGone reports whether the rules for lbName disappeared within
// the sync timeout. It fails with Errorf rather than Fatalf because it usually
// runs from t.Cleanup and the remaining cleanups still need to run.
func (f *Framework) waitForLBRulesGone(lbName string) bool {
	f.T.Helper()
	deadline := time.Now().Add(lbSyncTimeout)
	var lastErr error
	for time.Now().Before(deadline) {
		rules, err := f.LBRules(lbName)
		lastErr = err
		if err == nil && len(rules) == 0 {
			return true
		}
		time.Sleep(lbSyncInterval)
	}
	f.T.Errorf("load balancer rules for %s were not cleaned up within %s "+
		"(last list error: %v)", lbName, lbSyncTimeout, lastErr)
	return false
}

// settlePublicIP waits for a deleted service's public IP to leave the allocated
// state, so the next test cannot recycle an IP whose previous owner is still
// tearing down. It is a courtesy to the following test rather than an assertion
// about this one, so a timeout only logs.
func (f *Framework) settlePublicIP(ingressIP string, svc *corev1.Service) {
	if ingressIP == "" {
		return
	}
	deadline := time.Now().Add(lbSyncTimeout)
	for time.Now().Before(deadline) {
		ip, err := f.PublicIPByAddress(ingressIP)
		if err == nil && (ip == nil || ip.Allocated == "") {
			return
		}
		time.Sleep(lbSyncInterval)
	}
	f.T.Logf("warning: public IP %s was not released within %s after deleting %s/%s",
		ingressIP, lbSyncTimeout, svc.Namespace, svc.Name)
}

// serviceIngressIP returns the load balancer ingress IP currently on the
// service, or "" if the service is gone or has no ingress IP.
func (f *Framework) serviceIngressIP(svc *corev1.Service) string {
	current, err := f.K8s.CoreV1().Services(svc.Namespace).Get(
		context.Background(), svc.Name, metav1.GetOptions{})
	if err != nil || len(current.Status.LoadBalancer.Ingress) == 0 {
		return ""
	}
	return current.Status.LoadBalancer.Ingress[0].IP
}

// defaultLoadBalancerName mirrors cloudprovider.DefaultLoadBalancerName: "a"
// followed by the service UID with dashes stripped, truncated to 32 chars.
func defaultLoadBalancerName(svc *corev1.Service) string {
	name := "a" + strings.ReplaceAll(string(svc.UID), "-", "")
	if len(name) > 32 {
		name = name[:32]
	}
	return name
}

// LBRules returns the CloudStack load balancer rules whose names start with
// the given LB name.
func (f *Framework) LBRules(lbName string) ([]*cloudstack.LoadBalancerRule, error) {
	p := f.CS.LoadBalancer.NewListLoadBalancerRulesParams()
	p.SetKeyword(lbName)
	p.SetListall(true)
	if f.ProjectID != "" {
		p.SetProjectid(f.ProjectID)
	}
	resp, err := f.CS.LoadBalancer.ListLoadBalancerRules(p)
	if err != nil {
		return nil, err
	}
	var rules []*cloudstack.LoadBalancerRule
	for _, r := range resp.LoadBalancerRules {
		if strings.HasPrefix(r.Name, lbName) {
			rules = append(rules, r)
		}
	}
	return rules, nil
}

// WaitForIngressIP waits until the service has a load balancer ingress entry
// and returns it.
func (f *Framework) WaitForIngressIP(svc *corev1.Service) corev1.LoadBalancerIngress {
	f.T.Helper()
	var ingress corev1.LoadBalancerIngress
	f.Eventually(lbSyncTimeout, lbSyncInterval,
		fmt.Sprintf("service %s/%s to get an ingress address", svc.Namespace, svc.Name),
		func() (bool, error) {
			current, err := f.K8s.CoreV1().Services(svc.Namespace).Get(
				context.Background(), svc.Name, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			if len(current.Status.LoadBalancer.Ingress) == 0 {
				return false, nil
			}
			ingress = current.Status.LoadBalancer.Ingress[0]
			return true, nil
		})
	return ingress
}

// WaitForLBRules waits until exactly want rules exist for lbName and returns them.
func (f *Framework) WaitForLBRules(lbName string, want int) []*cloudstack.LoadBalancerRule {
	f.T.Helper()
	var rules []*cloudstack.LoadBalancerRule
	f.Eventually(lbSyncTimeout, lbSyncInterval,
		fmt.Sprintf("%d load balancer rule(s) named %s-*", want, lbName),
		func() (bool, error) {
			var err error
			rules, err = f.LBRules(lbName)
			if err != nil {
				return false, err
			}
			if len(rules) != want {
				names := make([]string, 0, len(rules))
				for _, r := range rules {
					names = append(names, r.Name)
				}
				return false, fmt.Errorf("saw %d rule(s) %v, want %d", len(rules), names, want)
			}
			return true, nil
		})
	return rules
}

// StickinessPolicies lists the stickiness policies of a rule, skipping revoked ones CloudStack
// has not removed yet.
func (f *Framework) StickinessPolicies(ruleID string) ([]cloudstack.LBStickinessPolicyStickinesspolicy, error) {
	p := f.CS.LoadBalancer.NewListLBStickinessPoliciesParams()
	p.SetLbruleid(ruleID)
	resp, err := f.CS.LoadBalancer.ListLBStickinessPolicies(p)
	if err != nil {
		return nil, err
	}
	var live []cloudstack.LBStickinessPolicyStickinesspolicy
	for _, wrapper := range resp.LBStickinessPolicies {
		for _, policy := range wrapper.Stickinesspolicy {
			if !strings.EqualFold(policy.State, "Revoked") {
				live = append(live, policy)
			}
		}
	}
	return live, nil
}

// WaitForStickinessPolicy waits until the rule has exactly one policy, with the given method and
// parameters, and returns it.
func (f *Framework) WaitForStickinessPolicy(ruleID, method string, params map[string]string) cloudstack.LBStickinessPolicyStickinesspolicy {
	f.T.Helper()
	var policy cloudstack.LBStickinessPolicyStickinesspolicy
	f.Eventually(lbSyncTimeout, lbSyncInterval,
		fmt.Sprintf("rule %s to carry one %s stickiness policy with params %v", ruleID, method, params),
		func() (bool, error) {
			live, err := f.StickinessPolicies(ruleID)
			if err != nil {
				return false, err
			}
			if len(live) != 1 {
				return false, fmt.Errorf("rule has %d live policies", len(live))
			}
			if !strings.EqualFold(live[0].Methodname, method) || !maps.Equal(live[0].Params, params) {
				return false, fmt.Errorf("policy is %s %v", live[0].Methodname, live[0].Params)
			}
			policy = live[0]
			return true, nil
		})
	return policy
}

// WaitForNoStickinessPolicy waits until the rule has no stickiness policy.
func (f *Framework) WaitForNoStickinessPolicy(ruleID string) {
	f.T.Helper()
	f.Eventually(lbSyncTimeout, lbSyncInterval, fmt.Sprintf("rule %s to carry no stickiness policy", ruleID),
		func() (bool, error) {
			live, err := f.StickinessPolicies(ruleID)
			if err != nil {
				return false, err
			}
			if len(live) != 0 {
				return false, fmt.Errorf("rule has %d live policies", len(live))
			}
			return true, nil
		})
}

// CreateStickinessPolicy adds a policy to a rule through the CloudStack API, the way an operator
// would by hand, and returns its ID.
func (f *Framework) CreateStickinessPolicy(ruleID, name, method string, params map[string]string) string {
	f.T.Helper()
	p := f.CS.LoadBalancer.NewCreateLBStickinessPolicyParams(ruleID, method, name)
	p.SetParam(params)
	resp, err := f.CS.LoadBalancer.CreateLBStickinessPolicy(p)
	if err != nil {
		f.T.Fatalf("creating stickiness policy %s on rule %s: %v", name, ruleID, err)
	}
	if len(resp.Stickinesspolicy) == 0 {
		f.T.Fatalf("creating stickiness policy %s on rule %s returned no policy", name, ruleID)
	}
	return resp.Stickinesspolicy[0].Id
}

// ResyncAndWait makes the service controller sync svc again, by changing an annotation the CCM
// ignores, and waits for the sync to succeed. EnsureLoadBalancer only runs when a Service changes
// or the controller restarts, so tests need this to check what a sync leaves alone.
func (f *Framework) ResyncAndWait(svc *corev1.Service) {
	f.T.Helper()
	before, err := f.ensuredCount(svc)
	if err != nil {
		f.T.Fatalf("counting reconciles of service %s/%s: %v", svc.Namespace, svc.Name, err)
	}
	f.UpdateService(svc, func(s *corev1.Service) {
		if s.Annotations == nil {
			s.Annotations = map[string]string{}
		}
		s.Annotations[resyncAnnotation] = strconv.FormatInt(time.Now().UnixNano(), 10)
	})
	f.Eventually(lbSyncTimeout, lbSyncInterval, fmt.Sprintf("service %s/%s to be reconciled again", svc.Namespace, svc.Name),
		func() (bool, error) {
			after, err := f.ensuredCount(svc)
			return after > before, err
		})
}

// ensuredCount counts the successful syncs recorded for svc, including repeats that Kubernetes
// folded into one event.
func (f *Framework) ensuredCount(svc *corev1.Service) (int32, error) {
	events, err := f.K8s.CoreV1().Events(svc.Namespace).List(context.Background(), metav1.ListOptions{
		FieldSelector: "involvedObject.name=" + svc.Name + ",reason=EnsuredLoadBalancer",
	})
	if err != nil {
		return 0, err
	}
	var total int32
	for _, event := range events.Items {
		count := max(event.Count, 1)
		if event.Series != nil {
			count = max(count, event.Series.Count)
		}
		total += count
	}
	return total, nil
}

// WaitForSyncFailure waits until a failed sync of svc is reported with a message containing substr.
func (f *Framework) WaitForSyncFailure(svc *corev1.Service, substr string) {
	f.T.Helper()
	f.Eventually(lbSyncTimeout, lbSyncInterval, fmt.Sprintf("a failed sync of service %s/%s mentioning %q", svc.Namespace, svc.Name, substr),
		func() (bool, error) {
			events, err := f.K8s.CoreV1().Events(svc.Namespace).List(context.Background(), metav1.ListOptions{
				FieldSelector: "involvedObject.name=" + svc.Name + ",reason=SyncLoadBalancerFailed",
			})
			if err != nil {
				return false, err
			}
			for _, event := range events.Items {
				if strings.Contains(event.Message, substr) {
					return true, nil
				}
			}
			return false, nil
		})
}

// ruleIDsByPort maps the public port of each load balancer rule to the rule's id.
func ruleIDsByPort(rules []*cloudstack.LoadBalancerRule) map[string]string {
	ids := make(map[string]string, len(rules))
	for _, rule := range rules {
		ids[rule.Publicport] = rule.Id
	}
	return ids
}

// RuleInstanceCount returns how many VMs are assigned to a load balancer rule.
func (f *Framework) RuleInstanceCount(ruleID string) (int, error) {
	p := f.CS.LoadBalancer.NewListLoadBalancerRuleInstancesParams(ruleID)
	resp, err := f.CS.LoadBalancer.ListLoadBalancerRuleInstances(p)
	if err != nil {
		return 0, err
	}
	return len(resp.LoadBalancerRuleInstances), nil
}

// FirewallRules lists the firewall rules on a public IP.
func (f *Framework) FirewallRules(publicIPID string) ([]*cloudstack.FirewallRule, error) {
	p := f.CS.Firewall.NewListFirewallRulesParams()
	p.SetIpaddressid(publicIPID)
	p.SetListall(true)
	if f.ProjectID != "" {
		p.SetProjectid(f.ProjectID)
	}
	resp, err := f.CS.Firewall.ListFirewallRules(p)
	if err != nil {
		return nil, err
	}
	return resp.FirewallRules, nil
}

// ACLRules lists the network ACL rules on an ACL list.
func (f *Framework) ACLRules(aclListID string) ([]*cloudstack.NetworkACL, error) {
	p := f.CS.NetworkACL.NewListNetworkACLsParams()
	p.SetAclid(aclListID)
	p.SetListall(true)
	if f.ProjectID != "" {
		p.SetProjectid(f.ProjectID)
	}
	resp, err := f.CS.NetworkACL.ListNetworkACLs(p)
	if err != nil {
		return nil, err
	}
	return resp.NetworkACLs, nil
}

// aclRuleMarker is the reason the CCM gives the Network ACL rules it creates for a load balancer.
func aclRuleMarker(lbName string) string {
	return "Managed by the CloudStack Kubernetes Provider for " + lbName
}

// ACLRule fetches one rule of an ACL list, or returns nil when the rule no longer exists.
func (f *Framework) ACLRule(aclListID, id string) (*cloudstack.NetworkACL, error) {
	rules, err := f.ACLRules(aclListID)
	if err != nil {
		return nil, err
	}
	for _, r := range rules {
		if r.Id == id {
			return r, nil
		}
	}
	return nil, nil
}

// CreateACLRule adds an ingress tcp rule with no reason for one port to an ACL list through the
// CloudStack API, the way an operator would, and returns its ID. Cleanup deletes the rule unless
// it is already gone. The CIDR is always sent, because CloudStack 4.17 and later stores
// 0.0.0.0/0,::/0 when it is left out.
func (f *Framework) CreateACLRule(aclListID string, port int, cidr string) string {
	f.T.Helper()
	p := f.CS.NetworkACL.NewCreateNetworkACLParams("tcp")
	p.SetAclid(aclListID)
	p.SetAction("Allow")
	p.SetCidrlist([]string{cidr})
	p.SetStartport(port)
	p.SetEndport(port)
	p.SetTraffictype("Ingress")
	resp, err := f.CS.NetworkACL.CreateNetworkACL(p)
	if err != nil {
		f.T.Fatalf("creating ACL rule for port %d: %v", port, err)
	}

	id := resp.Id
	f.T.Cleanup(func() {
		aclRule, err := f.ACLRule(aclListID, id)
		if err != nil {
			f.T.Errorf("looking up ACL rule %s for cleanup: %v", id, err)
			return
		}
		if aclRule == nil {
			return
		}
		if _, err := f.CS.NetworkACL.DeleteNetworkACL(f.CS.NetworkACL.NewDeleteNetworkACLParams(id)); err != nil {
			f.T.Errorf("deleting ACL rule %s: %v", id, err)
		}
	})
	return id
}

// PublicIP fetches a public IP address record by its ID.
func (f *Framework) PublicIP(id string) (*cloudstack.PublicIpAddress, error) {
	p := f.CS.Address.NewListPublicIpAddressesParams()
	p.SetId(id)
	p.SetListall(true)
	p.SetAllocatedonly(false)
	if f.ProjectID != "" {
		p.SetProjectid(f.ProjectID)
	}
	resp, err := f.CS.Address.ListPublicIpAddresses(p)
	if err != nil {
		return nil, err
	}
	if len(resp.PublicIpAddresses) == 0 {
		return nil, nil
	}
	return resp.PublicIpAddresses[0], nil
}

// FreePublicIP returns an unallocated public IP address from the zone's range.
//
// Unlike PublicIP, this is deliberately not project-scoped: a free IP belongs
// to the zone's public range and has no owner yet, so filtering by project
// would exclude every candidate.
func (f *Framework) FreePublicIP() (string, error) {
	p := f.CS.Address.NewListPublicIpAddressesParams()
	p.SetAllocatedonly(false)
	p.SetListall(true)
	p.SetState("Free")
	resp, err := f.CS.Address.ListPublicIpAddresses(p)
	if err != nil {
		return "", err
	}
	if len(resp.PublicIpAddresses) == 0 {
		return "", fmt.Errorf("no free public IP addresses available")
	}
	return resp.PublicIpAddresses[0].Ipaddress, nil
}

// PublicIPByAddress fetches a public IP address record by its address, or nil.
//
// Also not project-scoped: this is used to assert that an IP was released, and
// a released IP is no longer a project resource. Scoping it would hide exactly
// the state the assertion is looking for.
func (f *Framework) PublicIPByAddress(addr string) (*cloudstack.PublicIpAddress, error) {
	p := f.CS.Address.NewListPublicIpAddressesParams()
	p.SetIpaddress(addr)
	p.SetAllocatedonly(false)
	p.SetListall(true)
	resp, err := f.CS.Address.ListPublicIpAddresses(p)
	if err != nil {
		return nil, err
	}
	if len(resp.PublicIpAddresses) == 0 {
		return nil, nil
	}
	return resp.PublicIpAddresses[0], nil
}

// VMByName returns the CloudStack VM with the given name, or nil.
func (f *Framework) VMByName(name string) (*cloudstack.VirtualMachine, error) {
	vm, count, err := f.CS.VirtualMachine.GetVirtualMachineByName(
		name, cloudstack.WithProject(f.ProjectID))
	if err != nil {
		if count == 0 {
			return nil, nil
		}
		return nil, err
	}
	return vm, nil
}

// Nodes returns all nodes of the cluster under test.
func (f *Framework) Nodes() []corev1.Node {
	f.T.Helper()
	nodes, err := f.K8s.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		f.T.Fatalf("listing nodes: %v", err)
	}
	return nodes.Items
}

// Node returns the named node, failing the test if it cannot be read.
func (f *Framework) Node(name string) *corev1.Node {
	f.T.Helper()
	node, err := f.K8s.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		f.T.Fatalf("getting node %s: %v", name, err)
	}
	return node
}

// nodeReady reports whether the node's Ready condition is True.
func nodeReady(node *corev1.Node) bool {
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// hasTaint reports whether the node carries a taint with the given key.
func hasTaint(node *corev1.Node, key string) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Key == key {
			return true
		}
	}
	return false
}

// WaitForNode waits until cond holds for the named node.
func (f *Framework) WaitForNode(name, desc string, cond func(*corev1.Node) bool) {
	f.T.Helper()
	f.Eventually(nodeSyncTimeout, nodeSyncInterval, fmt.Sprintf("node %s %s", name, desc),
		func() (bool, error) {
			node, err := f.K8s.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			return cond(node), nil
		})
}

// kindNode reports whether the node is a local kind container, so kubelet can reach it.
func kindNode(name string) bool {
	return exec.Command("docker", "inspect", "--type", "container", name).Run() == nil
}

// kubelet runs `systemctl <action> kubelet` in a kind node's container.
func kubelet(node, action string) error {
	out, err := exec.Command("docker", "exec", node, "systemctl", action, "kubelet").CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s kubelet on %s: %w: %s", action, node, err, out)
	}
	return nil
}

// VMState returns the state of a CloudStack VM, such as Running or Stopped.
func (f *Framework) VMState(id string) (string, error) {
	vm, _, err := f.CS.VirtualMachine.GetVirtualMachineByID(id, cloudstack.WithProject(f.ProjectID))
	if err != nil {
		return "", err
	}
	return vm.State, nil
}

// StopVM stops a CloudStack VM and waits for the job to finish.
func (f *Framework) StopVM(id string) {
	f.T.Helper()
	if _, err := f.CS.VirtualMachine.StopVirtualMachine(f.CS.VirtualMachine.NewStopVirtualMachineParams(id)); err != nil {
		f.T.Fatalf("stopping VM %s: %v", id, err)
	}
}

// StartVM starts a CloudStack VM and waits for the job to finish. It reports
// failure with Errorf because it also runs from t.Cleanup.
func (f *Framework) StartVM(id string) {
	f.T.Helper()
	if _, err := f.CS.VirtualMachine.StartVirtualMachine(f.CS.VirtualMachine.NewStartVirtualMachineParams(id)); err != nil {
		f.T.Errorf("starting VM %s: %v", id, err)
	}
}

// UpdateService applies mutate to the latest version of the service and
// updates it. A conflict means another writer (usually the CCM) won the race,
// so the service is re-read and the update retried. Any other error fails the
// test immediately: retrying it until the timeout would just bury the real
// cause under a generic "timed out" message.
func (f *Framework) UpdateService(svc *corev1.Service, mutate func(*corev1.Service)) *corev1.Service {
	f.T.Helper()
	var updated *corev1.Service
	f.Eventually(30*time.Second, time.Second, "service update to apply without conflicting",
		func() (bool, error) {
			current, err := f.K8s.CoreV1().Services(svc.Namespace).Get(
				context.Background(), svc.Name, metav1.GetOptions{})
			if err != nil {
				f.T.Fatalf("getting service %s/%s: %v", svc.Namespace, svc.Name, err)
			}
			mutate(current)
			updated, err = f.K8s.CoreV1().Services(svc.Namespace).Update(
				context.Background(), current, metav1.UpdateOptions{})
			if apierrors.IsConflict(err) {
				return false, err
			}
			if err != nil {
				f.T.Fatalf("updating service %s/%s: %v", svc.Namespace, svc.Name, err)
			}
			return true, nil
		})
	return updated
}
