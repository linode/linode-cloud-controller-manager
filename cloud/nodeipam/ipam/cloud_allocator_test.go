/*
Copyright 2016 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ipam

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/appscode/go/wait"
	"github.com/golang/mock/gomock"
	"github.com/linode/linodego/v2"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/kubernetes/pkg/controller/nodeipam/ipam/cidrset"
	"k8s.io/kubernetes/pkg/controller/nodeipam/ipam/test"
	"k8s.io/kubernetes/pkg/controller/testutil"
	"k8s.io/kubernetes/test/utils/ktesting"
	netutils "k8s.io/utils/net"

	"github.com/linode/linode-cloud-controller-manager/cloud/linode/client/mocks"
	"github.com/linode/linode-cloud-controller-manager/cloud/linode/options"
	"github.com/linode/linode-cloud-controller-manager/cloud/linode/services"
)

type testCase struct {
	description     string
	linodeClient    *mocks.MockClient
	fakeNodeHandler *testutil.FakeNodeHandler
	allocatorParams CIDRAllocatorParams
	// key is index of the cidr allocated
	expectedAllocatedCIDR map[int]string
	allocatedCIDRs        map[int][]string
	// should controller creation fail?
	ctrlCreateFail bool
	instance       *linodego.Instance
}

func TestComputeStableIPv6PodCIDR(t *testing.T) {
	for _, tc := range []struct {
		name        string
		baseCIDR    string
		desiredMask int
		wantCIDR    string
		wantOK      bool
	}{
		{name: "nil base", baseCIDR: "", desiredMask: 112, wantOK: false},
		{name: "non-/112 desired", baseCIDR: "2300:5800:2:1::/64", desiredMask: 120, wantOK: false},
		{name: "success /64 -> mnemonic /112", baseCIDR: "2300:5800:2:1::/64", desiredMask: 112, wantCIDR: "2300:5800:2:1:0:c::/112", wantOK: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var baseIP net.IP
			if tc.baseCIDR != "" {
				ip, _, err := net.ParseCIDR(tc.baseCIDR)
				if err != nil {
					t.Fatalf("parse base cidr: %v", err)
				}
				baseIP = ip
			}
			got, ok := getIPv6PodCIDR(baseIP, tc.desiredMask)
			if ok != tc.wantOK {
				t.Fatalf("ok mismatch: got %v want %v (gotCIDR=%v)", ok, tc.wantOK, func() string {
					if got != nil {
						return got.String()
					}
					return ""
				}())
			}
			if !tc.wantOK {
				if got != nil {
					t.Fatalf("expected nil cidr on failure, got %v", got.String())
				}
				return
			}
			if got == nil {
				t.Fatalf("expected non-nil cidr")
			}
			if got.String() != tc.wantCIDR {
				t.Fatalf("cidr mismatch: got %s want %s", got.String(), tc.wantCIDR)
			}
		})
	}
}

func TestNewLinodeCIDRAllocatorFinalCIDRReservation(t *testing.T) {
	_, clusterCIDR, err := netutils.ParseCIDRSloppy("10.0.0.0/28")
	if err != nil {
		t.Fatalf("parse cluster cidr: %v", err)
	}

	for _, tc := range []struct {
		name        string
		vpcNames    []string
		subnetNames []string
		subnetCIDR  string
		wantCIDRs   []string
	}{
		{
			name:        "reserve final cidr when subnet end matches",
			vpcNames:    []string{"test-vpc"},
			subnetNames: []string{"default"},
			subnetCIDR:  "10.0.0.0/28",
			wantCIDRs:   []string{"10.0.0.0/30", "10.0.0.4/30", "10.0.0.8/30"},
		},
		{
			name:      "do not reserve final cidr without subnet target",
			wantCIDRs: []string{"10.0.0.0/30", "10.0.0.4/30", "10.0.0.8/30", "10.0.0.12/30"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setNodeIPAMSubnetOptionsForTest(t, tc.vpcNames, tc.subnetNames)

			var client *mocks.MockClient
			if tc.subnetCIDR != "" {
				ctrl := gomock.NewController(t)
				client = mocks.NewMockClient(ctrl)
				expectNodeIPAMSubnetLookup(client, tc.subnetCIDR)
			}

			_, tCtx := ktesting.NewTestContext(t)
			fakeNodeHandler := &testutil.FakeNodeHandler{Clientset: fake.NewClientset()}
			allocatorParams := CIDRAllocatorParams{
				ClusterCIDRs:      []*net.IPNet{clusterCIDR},
				ServiceCIDR:       nil,
				NodeCIDRMaskSizes: []int{30, 112},
			}

			allocator, err := NewLinodeCIDRAllocator(tCtx, client, fakeNodeHandler, test.FakeNodeInformer(fakeNodeHandler), allocatorParams, nil)
			if err != nil {
				t.Fatalf("failed to create allocator: %v", err)
			}

			cloudAllocator, ok := allocator.(*cloudAllocator)
			if !ok {
				t.Fatalf("found non-default implementation of CIDRAllocator")
			}

			for i, wantCIDR := range tc.wantCIDRs {
				cidr, err := cloudAllocator.cidrSet.AllocateNext()
				if err != nil {
					t.Fatalf("unexpected error allocating cidr %d: %v", i, err)
				}
				if cidr.String() != wantCIDR {
					t.Fatalf("unexpected cidr %d: got %s want %s", i, cidr.String(), wantCIDR)
				}
			}

			if _, err := cloudAllocator.cidrSet.AllocateNext(); !errors.Is(err, cidrset.ErrCIDRRangeNoCIDRsRemaining) {
				t.Fatalf("expected cidr exhaustion after allocations, got %v", err)
			}
		})
	}
}

func TestShouldReserveFinalIPv4Block(t *testing.T) {
	_, clusterCIDR, err := net.ParseCIDR("10.0.4.0/22")
	if err != nil {
		t.Fatalf("parse cluster cidr: %v", err)
	}

	for _, tc := range []struct {
		name        string
		vpcNames    []string
		subnetNames []string
		subnetCIDR  string
		want        bool
	}{
		{
			name:        "cluster and subnet share end ip so reserve",
			vpcNames:    []string{"test-vpc"},
			subnetNames: []string{"default"},
			subnetCIDR:  "10.0.0.0/21",
			want:        true,
		},
		{
			name:        "cluster and subnet end ip differ so no reserve",
			vpcNames:    []string{"test-vpc"},
			subnetNames: []string{"default"},
			subnetCIDR:  "10.0.0.0/20",
			want:        false,
		},
		{
			name:     "missing subnet target does not reserve",
			vpcNames: []string{"test-vpc"},
			want:     false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setNodeIPAMSubnetOptionsForTest(t, tc.vpcNames, tc.subnetNames)

			var client *mocks.MockClient
			if tc.subnetCIDR != "" {
				ctrl := gomock.NewController(t)
				client = mocks.NewMockClient(ctrl)
				expectNodeIPAMSubnetLookup(client, tc.subnetCIDR)
			}

			reserve, err := shouldReserveFinalIPv4Block(context.Background(), client, clusterCIDR)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if reserve != tc.want {
				t.Fatalf("unexpected reserve result: got %t want %t", reserve, tc.want)
			}
		})
	}
}

func expectNodeIPAMSubnetLookup(client *mocks.MockClient, subnetCIDR string) {
	client.EXPECT().ListVPCs(gomock.Any(), gomock.Any()).Return([]linodego.VPC{{ID: 1, Label: "test-vpc"}}, nil)
	client.EXPECT().ListVPCSubnets(gomock.Any(), 1, gomock.Any()).Return([]linodego.VPCSubnet{{ID: 2, Label: "default"}}, nil)
	client.EXPECT().GetVPCSubnet(gomock.Any(), 1, 2).Return(&linodego.VPCSubnet{ID: 2, Label: "default", IPv4: subnetCIDR}, nil)
}

func setNodeIPAMSubnetOptionsForTest(t *testing.T, vpcNames, subnetNames []string) {
	t.Helper()

	prevVPCNames := options.Options.VPCNames
	prevSubnetNames := options.Options.SubnetNames
	prevVpcIDs := services.VpcIDs
	prevSubnetIDs := services.SubnetIDs

	options.Options.VPCNames = vpcNames
	options.Options.SubnetNames = subnetNames
	services.VpcIDs = map[string]int{}
	services.SubnetIDs = map[services.SubnetKey]int{}

	t.Cleanup(func() {
		options.Options.VPCNames = prevVPCNames
		options.Options.SubnetNames = prevSubnetNames
		services.VpcIDs = prevVpcIDs
		services.SubnetIDs = prevSubnetIDs
	})
}

func TestGetIPv6RangeFromLinodeInterface(t *testing.T) {
	for _, tc := range []struct {
		iface         linodego.LinodeInterface
		expectedRange string
	}{
		{linodego.LinodeInterface{
			ID: 123,
			VPC: &linodego.VPCInterface{
				IPv6: linodego.VPCInterfaceIPv6{},
			},
		}, ""},
		{linodego.LinodeInterface{
			ID: 123,
			VPC: &linodego.VPCInterface{
				IPv6: linodego.VPCInterfaceIPv6{
					Ranges: []linodego.VPCInterfaceIPv6Range{{Range: "2001:db8::/64"}, {Range: "2001:db9::/64"}},
				},
			},
		}, "2001:db8::/64"},
		{linodego.LinodeInterface{
			ID: 123,
			VPC: &linodego.VPCInterface{
				IPv6: linodego.VPCInterfaceIPv6{
					SLAAC: []linodego.VPCInterfaceIPv6SLAAC{{Range: "2001:db8::/64"}, {Range: "2001:db9::/64"}},
				},
			},
		}, "2001:db8::/64"},
	} {
		if getIPv6RangeFromLinodeInterface(&tc.iface) != tc.expectedRange {
			t.Errorf("getIPv6RangeFromLinodeInterface(%+v) = %s, want %s", tc.iface, getIPv6RangeFromLinodeInterface(&tc.iface), tc.expectedRange)
		}
	}
}

func TestOccupyPreExistingCIDR(t *testing.T) {
	// all tests operate on a single node
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	client := mocks.NewMockClient(ctrl)
	testCases := []testCase{
		{
			description:  "success, single stack no node allocation",
			linodeClient: client,
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDRv4, _ := netutils.ParseCIDRSloppy("10.10.0.0/16")
					return []*net.IPNet{clusterCIDRv4}
				}(),
				ServiceCIDR:          nil,
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{24, 112},
			},
			allocatedCIDRs:        nil,
			expectedAllocatedCIDR: nil,
			ctrlCreateFail:        false,
		},
		{
			description:  "success, single stack correct node allocation",
			linodeClient: client,
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							PodCIDRs:   []string{"10.10.1.0/24"},
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDRv4, _ := netutils.ParseCIDRSloppy("10.10.0.0/16")
					return []*net.IPNet{clusterCIDRv4}
				}(),
				ServiceCIDR:          nil,
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{24, 112},
			},
			allocatedCIDRs:        nil,
			expectedAllocatedCIDR: nil,
			ctrlCreateFail:        false,
		},
		// failure cases
		{
			description:  "fail, single stack incorrect node allocation",
			linodeClient: client,
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							PodCIDRs:   []string{"172.10.1.0/24"},
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDRv4, _ := netutils.ParseCIDRSloppy("10.10.0.0/16")
					return []*net.IPNet{clusterCIDRv4}
				}(),
				ServiceCIDR:          nil,
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{24, 112},
			},
			allocatedCIDRs:        nil,
			expectedAllocatedCIDR: nil,
			ctrlCreateFail:        true,
		},
	}

	// test function
	tCtx := ktesting.Init(t)
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			// Initialize the cloud allocator.
			fakeNodeInformer := test.FakeNodeInformer(tc.fakeNodeHandler)
			nodeList, _ := tc.fakeNodeHandler.List(tCtx, metav1.ListOptions{})
			_, err := NewLinodeCIDRAllocator(tCtx, tc.linodeClient, tc.fakeNodeHandler, fakeNodeInformer, tc.allocatorParams, nodeList)
			if err == nil && tc.ctrlCreateFail {
				t.Fatalf("creating cloud allocator was expected to fail, but it did not")
			}
			if err != nil && !tc.ctrlCreateFail {
				t.Fatalf("creating cloud allocator was expected to succeed, but it did not")
			}
		})
	}
}

func TestAllocateOrOccupyCIDRSuccess(t *testing.T) {
	// Non-parallel test (overrides global var)
	oldNodePollInterval := nodePollInterval
	nodePollInterval = test.NodePollInterval
	defer func() {
		nodePollInterval = oldNodePollInterval
	}()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	client := mocks.NewMockClient(ctrl)
	// all tests operate on a single node
	testCases := []testCase{
		{
			description:  "When there's no ServiceCIDR return first CIDR in range",
			linodeClient: client,
			instance:     &linodego.Instance{ID: 12345},
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.211",
								},
							},
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/24")
					return []*net.IPNet{clusterCIDR}
				}(),
				ServiceCIDR:          nil,
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{30, 112},
			},
			expectedAllocatedCIDR: map[int]string{
				0: "127.123.234.0/30",
				1: "2300:5800:2:1:0:c::/112",
			},
		},
		{
			description:  "Correctly filter out ServiceCIDR",
			linodeClient: client,
			instance:     &linodego.Instance{ID: 12345},
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.211",
								},
							},
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/24")
					return []*net.IPNet{clusterCIDR}
				}(),
				ServiceCIDR: func() *net.IPNet {
					_, serviceCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/26")
					return serviceCIDR
				}(),
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{30, 112},
			},
			// it should return first /30 CIDR after service range
			expectedAllocatedCIDR: map[int]string{
				0: "127.123.234.64/30",
				1: "2300:5800:2:1:0:c::/112",
			},
		},
		{
			description:  "Correctly ignore already allocated CIDRs",
			linodeClient: client,
			instance:     &linodego.Instance{ID: 12345},
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.211",
								},
							},
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/24")
					return []*net.IPNet{clusterCIDR}
				}(),
				ServiceCIDR: func() *net.IPNet {
					_, serviceCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/26")
					return serviceCIDR
				}(),
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{30, 112},
			},
			allocatedCIDRs: map[int][]string{
				0: {"127.123.234.64/30", "127.123.234.68/30", "127.123.234.72/30", "127.123.234.80/30"},
			},
			expectedAllocatedCIDR: map[int]string{
				0: "127.123.234.76/30",
				1: "2300:5800:2:1:0:c::/112",
			},
		},
		{
			description:  "no double counting",
			linodeClient: client,
			instance:     &linodego.Instance{ID: 12345},
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							PodCIDRs:   []string{"10.10.0.0/24"},
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.202",
								},
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node1",
						},
						Spec: v1.NodeSpec{
							PodCIDRs:   []string{"10.10.2.0/24"},
							ProviderID: fmt.Sprintf("%s22345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.201",
								},
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node2",
						},
						Spec: v1.NodeSpec{
							ProviderID: fmt.Sprintf("%s32345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.211",
								},
							},
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDR, _ := netutils.ParseCIDRSloppy("10.10.0.0/22")
					return []*net.IPNet{clusterCIDR}
				}(),
				ServiceCIDR:          nil,
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{24, 112},
			},
			expectedAllocatedCIDR: map[int]string{
				0: "10.10.1.0/24",
				1: "2300:5800:2:1:0:c::/112",
			},
		},
		{
			description:  "When there's no ServiceCIDR return first CIDR in range with linode interfaces",
			linodeClient: client,
			instance:     &linodego.Instance{ID: 12345, InterfaceGeneration: linodego.GenerationLinode},
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.211",
								},
							},
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/24")
					return []*net.IPNet{clusterCIDR}
				}(),
				ServiceCIDR:          nil,
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{30, 112},
			},
			expectedAllocatedCIDR: map[int]string{
				0: "127.123.234.0/30",
				1: "2300:5800:2:1:0:c::/112",
			},
		},
		{
			description:  "Correctly filter out ServiceCIDR with linode interfaces",
			linodeClient: client,
			instance:     &linodego.Instance{ID: 12345, InterfaceGeneration: linodego.GenerationLinode},
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.211",
								},
							},
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/24")
					return []*net.IPNet{clusterCIDR}
				}(),
				ServiceCIDR: func() *net.IPNet {
					_, serviceCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/26")
					return serviceCIDR
				}(),
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{30, 112},
			},
			// it should return first /30 CIDR after service range
			expectedAllocatedCIDR: map[int]string{
				0: "127.123.234.64/30",
				1: "2300:5800:2:1:0:c::/112",
			},
		},
		{
			description:  "Correctly ignore already allocated CIDRs with linode interfaces",
			linodeClient: client,
			instance:     &linodego.Instance{ID: 12345, InterfaceGeneration: linodego.GenerationLinode},
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.211",
								},
							},
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/24")
					return []*net.IPNet{clusterCIDR}
				}(),
				ServiceCIDR: func() *net.IPNet {
					_, serviceCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/26")
					return serviceCIDR
				}(),
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{30, 112},
			},
			allocatedCIDRs: map[int][]string{
				0: {"127.123.234.64/30", "127.123.234.68/30", "127.123.234.72/30", "127.123.234.80/30"},
			},
			expectedAllocatedCIDR: map[int]string{
				0: "127.123.234.76/30",
				1: "2300:5800:2:1:0:c::/112",
			},
		},
		{
			description:  "no double counting with linode interfaces",
			linodeClient: client,
			instance:     &linodego.Instance{ID: 12345, InterfaceGeneration: linodego.GenerationLinode},
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							PodCIDRs:   []string{"10.10.0.0/24"},
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.202",
								},
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node1",
						},
						Spec: v1.NodeSpec{
							PodCIDRs:   []string{"10.10.2.0/24"},
							ProviderID: fmt.Sprintf("%s22345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.201",
								},
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node2",
						},
						Spec: v1.NodeSpec{
							ProviderID: fmt.Sprintf("%s32345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.211",
								},
							},
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDR, _ := netutils.ParseCIDRSloppy("10.10.0.0/22")
					return []*net.IPNet{clusterCIDR}
				}(),
				ServiceCIDR:          nil,
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{24, 112},
			},
			expectedAllocatedCIDR: map[int]string{
				0: "10.10.1.0/24",
				1: "2300:5800:2:1:0:c::/112",
			},
		},
	}

	// test function
	_, tCtx := ktesting.NewTestContext(t)
	testFunc := func(tc testCase) {
		fakeNodeInformer := test.FakeNodeInformer(tc.fakeNodeHandler)
		nodeList, _ := tc.fakeNodeHandler.List(tCtx, metav1.ListOptions{})
		tc.linodeClient.EXPECT().GetInstance(gomock.Any(), gomock.Any()).AnyTimes().Return(tc.instance, nil)
		if tc.instance.InterfaceGeneration == linodego.GenerationLinode {
			tc.linodeClient.EXPECT().ListInterfaces(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Return([]linodego.LinodeInterface{
				{
					ID: 12345,
					VPC: &linodego.VPCInterface{
						IPv6: linodego.VPCInterfaceIPv6{
							Ranges: []linodego.VPCInterfaceIPv6Range{{Range: "2300:5800:2:1::/64"}},
						},
					},
				},
			}, nil)
		} else {
			tc.linodeClient.EXPECT().ListInstanceConfigs(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Return([]linodego.InstanceConfig{
				{
					Interfaces: []linodego.InstanceConfigInterface{
						{
							VPCID:   new(12345),
							Purpose: linodego.InterfacePurposeVPC,
							IPv6: &linodego.InstanceConfigInterfaceIPv6{
								Ranges: []linodego.InstanceConfigInterfaceIPv6Range{
									{
										Range: "2300:5800:2:1::/64",
									},
								},
							},
						},
					},
				},
			}, nil)
		}
		allocator, err := NewLinodeCIDRAllocator(tCtx, tc.linodeClient, tc.fakeNodeHandler, fakeNodeInformer, tc.allocatorParams, nodeList)
		if err != nil {
			t.Errorf("%v: failed to create CIDRRangeAllocator with error %v", tc.description, err)
			return
		}
		cidrAllocator, ok := allocator.(*cloudAllocator)
		if !ok {
			t.Logf("%v: found non-default implementation of CIDRAllocator, skipping white-box test...", tc.description)
			return
		}
		cidrAllocator.nodesSynced = test.AlwaysReady
		cidrAllocator.recorder = testutil.NewFakeRecorder()
		go allocator.Run(tCtx)

		// this is a bit of white box testing
		// pre allocate the cidrs as per the test
		for _, allocatedList := range tc.allocatedCIDRs {
			for _, allocated := range allocatedList {
				_, cidr, err := netutils.ParseCIDRSloppy(allocated)
				if err != nil {
					t.Fatalf("%v: unexpected error when parsing CIDR %v: %v", tc.description, allocated, err)
				}
				if err = cidrAllocator.cidrSet.Occupy(cidr); err != nil {
					t.Fatalf("%v: unexpected error when occupying CIDR %v: %v", tc.description, allocated, err)
				}
			}
		}

		updateCount := 0
		for _, node := range tc.fakeNodeHandler.Existing {
			if node.Spec.PodCIDRs == nil {
				updateCount++
			}
			if err := allocator.AllocateOrOccupyCIDR(tCtx, node); err != nil {
				t.Errorf("%v: unexpected error in AllocateOrOccupyCIDR: %v", tc.description, err)
			}
		}
		if updateCount != 1 {
			t.Fatalf("test error: all tests must update exactly one node")
		}
		if err := test.WaitForUpdatedNodeWithTimeout(tc.fakeNodeHandler, updateCount, wait.ForeverTestTimeout); err != nil {
			t.Fatalf("%v: timeout while waiting for Node update: %v", tc.description, err)
		}

		if len(tc.expectedAllocatedCIDR) == 0 {
			// nothing further expected
			return
		}
		for _, updatedNode := range tc.fakeNodeHandler.GetUpdatedNodesCopy() {
			if len(updatedNode.Spec.PodCIDRs) == 0 {
				continue // not assigned yet
			}
			// match
			for podCIDRIdx, expectedPodCIDR := range tc.expectedAllocatedCIDR {
				if updatedNode.Spec.PodCIDRs[podCIDRIdx] != expectedPodCIDR {
					t.Errorf("%v: Unable to find allocated CIDR %v, found updated Nodes with CIDRs: %v", tc.description, expectedPodCIDR, updatedNode.Spec.PodCIDRs)
					break
				}
			}
		}
	}

	// run the test cases
	for _, tc := range testCases {
		testFunc(tc)
	}
}

func TestAllocateOrOccupyCIDRFailure(t *testing.T) {
	testCases := []testCase{
		{
			description:  "When there's no ServiceCIDR return first CIDR in range",
			linodeClient: nil,
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/28")
					return []*net.IPNet{clusterCIDR}
				}(),
				ServiceCIDR:          nil,
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{30, 112},
			},
			allocatedCIDRs: map[int][]string{
				0: {"127.123.234.0/30", "127.123.234.4/30", "127.123.234.8/30", "127.123.234.12/30"},
			},
		},
	}
	_, tCtx := ktesting.NewTestContext(t)
	testFunc := func(tc testCase) {
		// Initialize the cloud allocator.
		allocator, err := NewLinodeCIDRAllocator(tCtx, tc.linodeClient, tc.fakeNodeHandler, test.FakeNodeInformer(tc.fakeNodeHandler), tc.allocatorParams, nil)
		if err != nil {
			t.Logf("%v: failed to create NewLinodeCIDRAllocator with error %v", tc.description, err)
		}
		cloudAllocator, ok := allocator.(*cloudAllocator)
		if !ok {
			t.Logf("%v: found non-default implementation of CIDRAllocator, skipping white-box test...", tc.description)
			return
		}
		cloudAllocator.nodesSynced = test.AlwaysReady
		cloudAllocator.recorder = testutil.NewFakeRecorder()
		go allocator.Run(tCtx)

		// this is a bit of white box testing
		for _, allocatedList := range tc.allocatedCIDRs {
			for _, allocated := range allocatedList {
				_, cidr, err := netutils.ParseCIDRSloppy(allocated)
				if err != nil {
					t.Fatalf("%v: unexpected error when parsing CIDR %v: %v", tc.description, cidr, err)
				}
				err = cloudAllocator.cidrSet.Occupy(cidr)
				if err != nil {
					t.Fatalf("%v: unexpected error when occupying CIDR %v: %v", tc.description, cidr, err)
				}
			}
		}
		if err := allocator.AllocateOrOccupyCIDR(tCtx, tc.fakeNodeHandler.Existing[0]); err == nil {
			t.Errorf("%v: unexpected success in AllocateOrOccupyCIDR: %v", tc.description, err)
		}
		// We don't expect any updates, so just sleep for some time
		time.Sleep(time.Second)
		if len(tc.fakeNodeHandler.GetUpdatedNodesCopy()) != 0 {
			t.Fatalf("%v: unexpected update of nodes: %v", tc.description, tc.fakeNodeHandler.GetUpdatedNodesCopy())
		}
		if len(tc.expectedAllocatedCIDR) == 0 {
			// nothing further expected
			return
		}
		for _, updatedNode := range tc.fakeNodeHandler.GetUpdatedNodesCopy() {
			if len(updatedNode.Spec.PodCIDRs) == 0 {
				continue // not assigned yet
			}
			// match
			for podCIDRIdx, expectedPodCIDR := range tc.expectedAllocatedCIDR {
				if updatedNode.Spec.PodCIDRs[podCIDRIdx] == expectedPodCIDR {
					t.Errorf("%v: found cidr %v that should not be allocated on node with CIDRs:%v", tc.description, expectedPodCIDR, updatedNode.Spec.PodCIDRs)
					break
				}
			}
		}
	}
	for _, tc := range testCases {
		testFunc(tc)
	}
}

type releaseTestCase struct {
	description                      string
	linodeClient                     *mocks.MockClient
	fakeNodeHandler                  *testutil.FakeNodeHandler
	allocatorParams                  CIDRAllocatorParams
	expectedAllocatedCIDRFirstRound  map[int]string
	expectedAllocatedCIDRSecondRound map[int]string
	allocatedCIDRs                   map[int][]string
	cidrsToRelease                   [][]string
	instance                         *linodego.Instance
}

// checkFirstRoundAllocation verifies the outcome of the first AllocateOrOccupyCIDR call for tc,
// asserting either a successful allocation with node update, or an expected failure with no update.
func checkFirstRoundAllocation(t *testing.T, tc releaseTestCase, err error) {
	t.Helper()

	if len(tc.expectedAllocatedCIDRFirstRound) == 0 {
		if err == nil {
			t.Fatalf("%v: unexpected success in AllocateOrOccupyCIDR: %v", tc.description, err)
		}
		// We don't expect any updates here
		time.Sleep(time.Second)
		if len(tc.fakeNodeHandler.GetUpdatedNodesCopy()) != 0 {
			t.Fatalf("%v: unexpected update of nodes: %v", tc.description, tc.fakeNodeHandler.GetUpdatedNodesCopy())
		}
		return
	}

	if err != nil {
		t.Fatalf("%v: unexpected error in AllocateOrOccupyCIDR: %v", tc.description, err)
	}
	if err = test.WaitForUpdatedNodeWithTimeout(tc.fakeNodeHandler, 1, wait.ForeverTestTimeout); err != nil {
		t.Fatalf("%v: timeout while waiting for Node update: %v", tc.description, err)
	}
}

func TestReleaseCIDRSuccess(t *testing.T) {
	// Non-parallel test (overrides global var)
	oldNodePollInterval := nodePollInterval
	nodePollInterval = test.NodePollInterval
	defer func() {
		nodePollInterval = oldNodePollInterval
	}()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	client := mocks.NewMockClient(ctrl)
	testCases := []releaseTestCase{
		{
			description:  "Correctly release preallocated CIDR",
			linodeClient: client,
			instance:     &linodego.Instance{ID: 12345},
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.211",
								},
							},
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/28")
					return []*net.IPNet{clusterCIDR}
				}(),
				ServiceCIDR:          nil,
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{30, 112},
			},
			allocatedCIDRs: map[int][]string{
				0: {"127.123.234.0/30", "127.123.234.4/30", "127.123.234.8/30", "127.123.234.12/30"},
			},
			expectedAllocatedCIDRFirstRound: nil,
			cidrsToRelease: [][]string{
				{"127.123.234.4/30"},
			},
			expectedAllocatedCIDRSecondRound: map[int]string{
				0: "127.123.234.4/30",
			},
		},
		{
			description:  "Correctly recycle CIDR",
			linodeClient: client,
			instance:     &linodego.Instance{ID: 12345},
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.211",
								},
							},
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/28")
					return []*net.IPNet{clusterCIDR}
				}(),
				ServiceCIDR:          nil,
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{30, 112},
			},
			allocatedCIDRs: map[int][]string{
				0: {"127.123.234.4/30", "127.123.234.8/30", "127.123.234.12/30"},
			},
			expectedAllocatedCIDRFirstRound: map[int]string{
				0: "127.123.234.0/30",
			},
			cidrsToRelease: [][]string{
				{"127.123.234.0/30"},
			},
			expectedAllocatedCIDRSecondRound: map[int]string{
				0: "127.123.234.0/30",
			},
		},
		{
			description:  "Correctly release preallocated CIDR with linode interfaces",
			instance:     &linodego.Instance{ID: 12345, InterfaceGeneration: linodego.GenerationLinode},
			linodeClient: client,
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.211",
								},
							},
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/28")
					return []*net.IPNet{clusterCIDR}
				}(),
				ServiceCIDR:          nil,
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{30, 112},
			},
			allocatedCIDRs: map[int][]string{
				0: {"127.123.234.0/30", "127.123.234.4/30", "127.123.234.8/30", "127.123.234.12/30"},
			},
			expectedAllocatedCIDRFirstRound: nil,
			cidrsToRelease: [][]string{
				{"127.123.234.4/30"},
			},
			expectedAllocatedCIDRSecondRound: map[int]string{
				0: "127.123.234.4/30",
			},
		},
		{
			description:  "Correctly recycle CIDR with linode interfaces",
			instance:     &linodego.Instance{ID: 12345, InterfaceGeneration: linodego.GenerationLinode},
			linodeClient: client,
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Spec: v1.NodeSpec{
							ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
						},
						Status: v1.NodeStatus{
							Addresses: []v1.NodeAddress{
								{
									Type:    v1.NodeExternalIP,
									Address: "172.234.236.211",
								},
							},
						},
					},
				},
				Clientset: fake.NewClientset(),
			},
			allocatorParams: CIDRAllocatorParams{
				ClusterCIDRs: func() []*net.IPNet {
					_, clusterCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/28")
					return []*net.IPNet{clusterCIDR}
				}(),
				ServiceCIDR:          nil,
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{30, 112},
			},
			allocatedCIDRs: map[int][]string{
				0: {"127.123.234.4/30", "127.123.234.8/30", "127.123.234.12/30"},
			},
			expectedAllocatedCIDRFirstRound: map[int]string{
				0: "127.123.234.0/30",
			},
			cidrsToRelease: [][]string{
				{"127.123.234.0/30"},
			},
			expectedAllocatedCIDRSecondRound: map[int]string{
				0: "127.123.234.0/30",
			},
		},
	}
	logger, tCtx := ktesting.NewTestContext(t)
	testFunc := func(tc releaseTestCase) {
		tc.linodeClient.EXPECT().GetInstance(gomock.Any(), gomock.Any()).AnyTimes().Return(tc.instance, nil)
		if tc.instance.InterfaceGeneration == linodego.GenerationLinode {
			tc.linodeClient.EXPECT().ListInterfaces(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Return([]linodego.LinodeInterface{
				{
					ID: 12345,
					VPC: &linodego.VPCInterface{
						IPv6: linodego.VPCInterfaceIPv6{
							Ranges: []linodego.VPCInterfaceIPv6Range{{Range: "2300:5800:2:1::/64"}},
						},
					},
				},
			}, nil)
		} else {
			tc.linodeClient.EXPECT().ListInstanceConfigs(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Return([]linodego.InstanceConfig{
				{
					Interfaces: []linodego.InstanceConfigInterface{
						{
							VPCID:   new(12345),
							Purpose: linodego.InterfacePurposeVPC,
							IPv6: &linodego.InstanceConfigInterfaceIPv6{
								Ranges: []linodego.InstanceConfigInterfaceIPv6Range{
									{
										Range: "2300:5800:2:1::/64",
									},
								},
							},
						},
					},
				},
			}, nil)
		}
		allocator, _ := NewLinodeCIDRAllocator(tCtx, tc.linodeClient, tc.fakeNodeHandler, test.FakeNodeInformer(tc.fakeNodeHandler), tc.allocatorParams, nil)
		rangeAllocator, ok := allocator.(*cloudAllocator)
		if !ok {
			t.Logf("%v: found non-default implementation of CIDRAllocator, skipping white-box test...", tc.description)
			return
		}
		rangeAllocator.nodesSynced = test.AlwaysReady
		rangeAllocator.recorder = testutil.NewFakeRecorder()
		go allocator.Run(tCtx)

		// this is a bit of white box testing
		for _, allocatedList := range tc.allocatedCIDRs {
			for _, allocated := range allocatedList {
				_, cidr, err := netutils.ParseCIDRSloppy(allocated)
				if err != nil {
					t.Fatalf("%v: unexpected error when parsing CIDR %v: %v", tc.description, allocated, err)
				}
				err = rangeAllocator.cidrSet.Occupy(cidr)
				if err != nil {
					t.Fatalf("%v: unexpected error when occupying CIDR %v: %v", tc.description, allocated, err)
				}
			}
		}

		err := allocator.AllocateOrOccupyCIDR(tCtx, tc.fakeNodeHandler.Existing[0])
		checkFirstRoundAllocation(t, tc, err)
		for _, cidrToRelease := range tc.cidrsToRelease {
			nodeToRelease := v1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node0",
				},
			}
			nodeToRelease.Spec.PodCIDRs = cidrToRelease
			err = allocator.ReleaseCIDR(logger, &nodeToRelease)
			if err != nil {
				t.Fatalf("%v: unexpected error in ReleaseCIDR: %v", tc.description, err)
			}
		}
		if err = allocator.AllocateOrOccupyCIDR(tCtx, tc.fakeNodeHandler.Existing[0]); err != nil {
			t.Fatalf("%v: unexpected error in AllocateOrOccupyCIDR: %v", tc.description, err)
		}
		if err := test.WaitForUpdatedNodeWithTimeout(tc.fakeNodeHandler, 1, wait.ForeverTestTimeout); err != nil {
			t.Fatalf("%v: timeout while waiting for Node update: %v", tc.description, err)
		}

		if len(tc.expectedAllocatedCIDRSecondRound) == 0 {
			// nothing further expected
			return
		}
		for _, updatedNode := range tc.fakeNodeHandler.GetUpdatedNodesCopy() {
			if len(updatedNode.Spec.PodCIDRs) == 0 {
				continue // not assigned yet
			}
			// match
			for podCIDRIdx, expectedPodCIDR := range tc.expectedAllocatedCIDRSecondRound {
				if updatedNode.Spec.PodCIDRs[podCIDRIdx] != expectedPodCIDR {
					t.Errorf("%v: found cidr %v that should not be allocated on node with CIDRs:%v", tc.description, expectedPodCIDR, updatedNode.Spec.PodCIDRs)
					break
				}
			}
		}
	}

	for _, tc := range testCases {
		testFunc(tc)
	}
}

func TestNodeDeletionReleaseCIDR(t *testing.T) {
	_, clusterCIDRv4, err := netutils.ParseCIDRSloppy("10.10.0.0/16")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	_, allocatedCIDR, err := netutils.ParseCIDRSloppy("10.10.0.0/24")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	testCases := []struct {
		description       string
		nodeKey           string
		existingNodes     []*v1.Node
		shouldReleaseCIDR bool
	}{
		{
			description: "Regular node not under deletion",
			nodeKey:     "node0",
			existingNodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node0",
					},
					Spec: v1.NodeSpec{
						PodCIDR:    allocatedCIDR.String(),
						PodCIDRs:   []string{allocatedCIDR.String()},
						ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
					},
				},
			},
			shouldReleaseCIDR: false,
		},
		{
			description: "Node under deletion",
			nodeKey:     "node0",
			existingNodes: []*v1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "node0",
						DeletionTimestamp: &metav1.Time{Time: time.Now()},
					},
					Spec: v1.NodeSpec{
						PodCIDR:    allocatedCIDR.String(),
						PodCIDRs:   []string{allocatedCIDR.String()},
						ProviderID: fmt.Sprintf("%s12345", providerIDPrefix),
					},
				},
			},
			shouldReleaseCIDR: false,
		},
		{
			description:       "Node deleted",
			nodeKey:           "node0",
			existingNodes:     []*v1.Node{},
			shouldReleaseCIDR: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			allocatorParams := CIDRAllocatorParams{
				ClusterCIDRs: []*net.IPNet{clusterCIDRv4}, ServiceCIDR: nil,
				SecondaryServiceCIDR: nil,
				NodeCIDRMaskSizes:    []int{24, 112},
			}

			fakeNodeHandler := &testutil.FakeNodeHandler{
				Existing:  tc.existingNodes,
				Clientset: fake.NewClientset(),
			}
			_, tCtx := ktesting.NewTestContext(t)

			fakeNodeInformer := test.FakeNodeInformer(fakeNodeHandler)
			nodeList, err := fakeNodeHandler.List(tCtx, metav1.ListOptions{})
			if err != nil {
				t.Fatalf("Failed to get list of nodes %v", err)
			}
			allocator, err := NewLinodeCIDRAllocator(tCtx, nil, fakeNodeHandler, fakeNodeInformer, allocatorParams, nodeList)
			if err != nil {
				t.Fatalf("failed to create NewLinodeCIDRAllocator: %v", err)
			}
			cloudAllocator, ok := allocator.(*cloudAllocator)
			if !ok {
				t.Fatalf("found non-default implementation of CIDRAllocator")
			}
			cloudAllocator.nodesSynced = test.AlwaysReady
			cloudAllocator.recorder = testutil.NewFakeRecorder()

			if err = cloudAllocator.syncNode(tCtx, tc.nodeKey); err != nil {
				t.Fatalf("failed to run rangeAllocator.syncNode")
			}

			// if the allocated CIDR was released we expect the nextAllocated CIDR to be the same
			nextCIDR, err := cloudAllocator.cidrSet.AllocateNext()
			if err != nil {
				t.Fatalf("unexpected error trying to allocate next CIDR: %v", err)
			}
			expectedCIDR := "10.10.1.0/24" // existing allocated is 10.0.0.0/24
			if tc.shouldReleaseCIDR {
				expectedCIDR = allocatedCIDR.String() // if cidr was released we expect to reuse it. ie: 10.0.0.0/24
			}
			if nextCIDR.String() != expectedCIDR {
				t.Fatalf("Expected CIDR %s to be allocated next, but got: %v", expectedCIDR, nextCIDR.String())
			}
		})
	}
}

func TestAllocateOrOccupyCIDRReleasesIPv4WhenIPv6Fails(t *testing.T) {
	oldVPCNames := options.Options.VPCNames
	options.Options.VPCNames = nil
	defer func() {
		options.Options.VPCNames = oldVPCNames
	}()

	const linodeID = 12345
	testCases := []struct {
		description string
		providerID  string
		setupClient func(client *mocks.MockClient)
	}{
		{
			description: "node without a ProviderID yet",
			providerID:  "",
			setupClient: func(client *mocks.MockClient) {},
		},
		{
			description: "Linode API error while looking up the instance",
			providerID:  fmt.Sprintf("%s%d", providerIDPrefix, linodeID),
			setupClient: func(client *mocks.MockClient) {
				client.EXPECT().GetInstance(gomock.Any(), linodeID).AnyTimes().Return(nil, errors.New("api unavailable"))
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			_, tCtx := ktesting.NewTestContext(t)
			ctrl := gomock.NewController(t)
			client := mocks.NewMockClient(ctrl)
			tc.setupClient(client)

			fakeNodeHandler := &testutil.FakeNodeHandler{
				Existing: []*v1.Node{{
					ObjectMeta: metav1.ObjectMeta{Name: "node0"},
					Spec:       v1.NodeSpec{ProviderID: tc.providerID},
				}},
				Clientset: fake.NewClientset(),
			}
			_, clusterCIDR, _ := netutils.ParseCIDRSloppy("127.123.234.0/28")
			allocator, err := NewLinodeCIDRAllocator(tCtx, client, fakeNodeHandler, test.FakeNodeInformer(fakeNodeHandler), CIDRAllocatorParams{
				ClusterCIDRs:      []*net.IPNet{clusterCIDR},
				NodeCIDRMaskSizes: []int{30, 112},
			}, nil)
			if err != nil {
				t.Fatalf("failed to create allocator: %v", err)
			}
			cloudAllocator, ok := allocator.(*cloudAllocator)
			if !ok {
				t.Fatalf("unexpected allocator type %T", allocator)
			}

			// The /28 holds four /30 blocks. Retry more often than that, as the work queue would.
			for range 6 {
				if err := allocator.AllocateOrOccupyCIDR(tCtx, fakeNodeHandler.Existing[0]); err == nil {
					t.Fatalf("expected AllocateOrOccupyCIDR to fail")
				}
			}

			// All four blocks must still be free.
			for i := range 4 {
				if _, err := cloudAllocator.cidrSet.AllocateNext(); err != nil {
					t.Fatalf("IPv4 CIDRs leaked after failed IPv6 allocations, only %d of 4 left: %v", i, err)
				}
			}
		})
	}
}
