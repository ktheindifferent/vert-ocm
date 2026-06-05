package backend

import (
	"fmt"
	"math/rand"
	"time"

	"github.com/vertcoin-project/one-click-miner-vnext/logging"
	"github.com/vertcoin-project/one-click-miner-vnext/miners"
	"github.com/vertcoin-project/one-click-miner-vnext/pools"
	"github.com/vertcoin-project/one-click-miner-vnext/tracking"
	"github.com/vertcoin-project/one-click-miner-vnext/util"
)

const (
	donationAddress    = "Vu2WKVTv6YeAkCKrHKmMPXipB37oBJiQUi"
	donationPercentage = 5.0
	cycleDuration      = 100 * time.Minute
	donationDuration   = 5 * time.Minute
)

func (m *Backend) GetArgs() miners.BinaryArguments {
	m.donationMutex.RLock()
	donating := m.isDonating
	m.donationMutex.RUnlock()

	var poolToUse pools.Pool

	if donating {
		// Use WoolyPooly for donation mining
		poolToUse = pools.NewWoolypooly(donationAddress)
		logging.Infof("Mining for donation: %s on %s", donationAddress, poolToUse.GetName())
	} else {
		poolToUse = m.pool
		tracking.Track(tracking.TrackingRequest{
			Category: "Mining",
			Action:   "Switch Pool",
			Name:     fmt.Sprintf("%v", m.pool.GetName()),
		})
	}

	return miners.BinaryArguments{
		StratumUrl:       poolToUse.GetStratumUrl(),
		StratumUsername:  poolToUse.GetUsername(),
		StratumPassword:  poolToUse.GetPassword(),
		EnableIntegrated: m.getSetting("enableIntegrated"),
	}
}

func (m *Backend) GetPoolFee() string {
	return fmt.Sprintf("%0.2f%%", m.pool.GetFee())
}

func (m *Backend) GetPoolName() string {
	return m.pool.GetName()
}

func (m *Backend) PayoutInformation() {
	m.pool.OpenBrowserPayoutInfo(m.Address())
}

func (m *Backend) StartMining() bool {
	logging.Infof("Starting mining process...")

	tracking.Track(tracking.TrackingRequest{
		Category: "Mining",
		Action:   "Start",
	})

	args := m.GetArgs()

	startProcessMonitoring := make(chan bool)

	go func() {
		<-startProcessMonitoring
		continueLoop := true
		for continueLoop {
			newMinerBinaries := make([]*miners.BinaryRunner, 0)
			for _, br := range m.minerBinaries {
				if br.CheckRunning() == miners.RunningStateRapidFail {
					m.rapidFailures = append(m.rapidFailures, br)
					m.runtime.Events.Emit("minerRapidFail", br.MinerBinary.MainExecutableName)

				} else {
					newMinerBinaries = append(newMinerBinaries, br)
				}
			}

			m.minerBinaries = newMinerBinaries

			select {
			case <-m.stopMonitoring:
				continueLoop = false
			case <-time.After(time.Second):
			}
		}
		logging.Infof("Stopped monitoring thread")
	}()

	go func() {
		cycles := 0
		nhr := util.GetNetHash()
		th := util.GetTipHeight()
		var avgEarning float64
		continueLoop := true
		for continueLoop {
			cycles++
			if cycles > 600 {
				// Don't refresh this every time since we refresh it every second
				// and this pulls from Insight. Every 600s is fine (~every 4 blocks)
				nhr = util.GetNetHash()
				th = util.GetTipHeight()
				cycles = 0
			}
			hr := uint64(0)
			for _, br := range m.minerBinaries {
				hr += br.HashRate()
			}
			hashrate := float64(hr) / float64(1000)
			hashrateUnit := "kH/s"
			if hashrate > 1000 {
				hashrate /= 1000
				hashrateUnit = "MH/s"
			}
			if hashrate > 1000 {
				hashrate /= 1000
				hashrateUnit = "GH/s"
			}
			if hashrate > 1000 {
				hashrate /= 1000
				hashrateUnit = "TH/s"
			}
			m.runtime.Events.Emit("hashRate", fmt.Sprintf("%0.2f %s", hashrate, hashrateUnit))

			netHash := float64(nhr) / float64(1000000000)

			m.runtime.Events.Emit("networkHashRate", fmt.Sprintf("%0.2f %s", netHash, hashrateUnit))

			// Avoids wrong estimates when the backend is unavailable
			if th != 0 && nhr != 0 {
				coinsPerDay := util.GetCoinsPerDay(th)
				avgEarning = float64(hr) / float64(nhr) * float64(coinsPerDay)
			}

			m.runtime.Events.Emit("avgEarnings", fmt.Sprintf("%0.2f VTC", avgEarning))

			// Collect device information from all miners
			allDevices := []miners.DeviceInfo{}
			for _, br := range m.minerBinaries {
				devices := br.MinerImpl.GetDevices()
				allDevices = append(allDevices, devices...)
			}
			m.runtime.Events.Emit("miningDevices", allDevices)

			select {
			case <-m.stopHash:
				continueLoop = false
			case <-m.refreshHashChan:
			case <-time.After(time.Second):
			}
		}
	}()

	go func() {
		continueLoop := true
		var pb uint64
		for continueLoop {
			m.wal.Update()
			b, bi := m.wal.GetBalance()
			m.runtime.Events.Emit("balance", fmt.Sprintf("%0.8f", float64(b)/float64(100000000)))
			m.runtime.Events.Emit("balanceImmature", fmt.Sprintf("%0.8f", float64(bi)/float64(100000000)))
			logging.Infof("Updating pending pool payout...")
			newPb := m.pool.GetPendingPayout()
			pb = newPb
			m.runtime.Events.Emit("balancePendingPool", fmt.Sprintf("%0.8f", float64(pb)/float64(100000000)))
			select {
			case <-m.stopBalance:
				continueLoop = false
			case <-m.refreshBalanceChan:
			case <-time.After(time.Minute * 5):
			}
		}
	}()

	go func() {
		continueLoop := true
		for continueLoop {

			runningProcesses := 0
			for _, br := range m.minerBinaries {
				if br.IsRunning() {
					runningProcesses++
				}
			}

			m.runtime.Events.Emit("runningMiners", runningProcesses)

			timeout := time.Second * 1
			if runningProcesses > 0 {
				timeout = time.Second * 10
			}
			select {
			case <-m.stopRunningState:
				continueLoop = false
			case <-m.refreshRunningState:
			case <-time.After(timeout):
			}
		}
	}()

	// Donation timer goroutine
	go func() {
		continueLoop := true
		for continueLoop {
			// Calculate random start time for donation window (0-95 minutes into the cycle)
			maxDelay := cycleDuration - donationDuration
			randomDelay := time.Duration(rand.Int63n(int64(maxDelay)))

			logging.Infof("Next donation window will start in %v", randomDelay)

			// Wait for random delay before starting donation
			select {
			case <-m.stopDonation:
				continueLoop = false
				continue
			case <-time.After(randomDelay):
			}

			if !continueLoop {
				break
			}

			// Start donation period
			logging.Infof("Starting donation mining for %v", donationDuration)

			// Set donation flag
			m.donationMutex.Lock()
			m.isDonating = true
			m.donationMutex.Unlock()

			// Restart miners with donation address
			donationArgs := m.GetArgs()
			err := m.restartMinersWithArgs(donationArgs)
			if err != nil {
				logging.Errorf("Failed to start donation mining: %s", err.Error())
			}

			// Wait for donation period to complete
			select {
			case <-m.stopDonation:
				continueLoop = false
				// Ensure we switch back to user mining before stopping
				m.donationMutex.Lock()
				m.isDonating = false
				m.donationMutex.Unlock()
				userArgs := m.GetArgs()
				m.restartMinersWithArgs(userArgs)
				continue
			case <-time.After(donationDuration):
			}

			if !continueLoop {
				break
			}

			// End donation period, switch back to user mining
			logging.Infof("Donation period complete, switching back to user mining")

			// Clear donation flag
			m.donationMutex.Lock()
			m.isDonating = false
			m.donationMutex.Unlock()

			// Restart miners with user address
			userArgs := m.GetArgs()
			err = m.restartMinersWithArgs(userArgs)
			if err != nil {
				logging.Errorf("Failed to restart user mining: %s", err.Error())
			}

			// Wait for the rest of the cycle
			remainingCycle := cycleDuration - randomDelay - donationDuration
			logging.Infof("Donation cycle complete. Next cycle in %v", remainingCycle)

			select {
			case <-m.stopDonation:
				continueLoop = false
			case <-time.After(remainingCycle):
			}
		}
		logging.Infof("Stopped donation timer")
	}()

	for _, br := range m.minerBinaries {
		err := br.Start(args)
		if err != nil {
			m.StopMining()
			logging.Errorf("Failure to start %s: %s\n", br.MinerBinary.MainExecutableName, err.Error())
			return false
		}
	}

	startProcessMonitoring <- true

	return true
}

func (m *Backend) RefreshBalance() {

	m.refreshBalanceChan <- true
}

func (m *Backend) RefreshHashrate() {

	m.refreshHashChan <- true
}

func (m *Backend) RefreshRunningState() {

	m.refreshRunningState <- true
}

// restartMinersWithArgs safely stops and restarts all miners with new arguments
func (m *Backend) restartMinersWithArgs(newArgs miners.BinaryArguments) error {
	// Stop all miners first
	for _, br := range m.minerBinaries {
		err := br.Stop()
		if err != nil {
			logging.Errorf("Error stopping miner during restart: %s %v", br.MinerBinary.MainExecutableName, err)
		}
	}

	// Give miners time to fully stop
	time.Sleep(3 * time.Second)

	// Start all miners with new args
	for _, br := range m.minerBinaries {
		err := br.Start(newArgs)
		if err != nil {
			logging.Errorf("Error starting miner during restart: %s %v", br.MinerBinary.MainExecutableName, err)
			return err
		}
	}

	logging.Infof("Miners restarted successfully")
	return nil
}

func (m *Backend) StopMining() bool {
	tracking.Track(tracking.TrackingRequest{
		Category: "Mining",
		Action:   "Stop",
	})
	select {
	case m.stopMonitoring <- true:
	default:
	}
	select {
	case m.stopDonation <- true:
	default:
	}
	logging.Infof("Stopping mining process...")
	for _, br := range m.minerBinaries {
		err := br.Stop()
		if err != nil {
			logging.Errorf("Error stopping miner: %s %v", br.MinerBinary.MainExecutableName, err)
		}
	}
	select {
	case m.stopBalance <- true:
	default:
	}
	select {
	case m.stopHash <- true:
	default:
	}
	select {
	case m.stopRunningState <- true:
	default:
	}
	// Reset donation state
	m.donationMutex.Lock()
	m.isDonating = false
	m.donationMutex.Unlock()
	return true
}
