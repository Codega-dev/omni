%global debug_package %{nil}

Name:           omni-release
Version:        %{version}
Release:        %{release}
Summary:        dnf repositories and signing keys for omni
License:        Proprietary
BuildArch:      noarch

# The repository definitions and keys are plain files from the omni source
# tree; build-rpm.sh puts them in the SOURCES directory.
Source0:        omni.repo
Source1:        RPM-GPG-KEY-omni
Source2:        omni-pgdg.repo
Source3:        RPM-GPG-KEY-omni-pgdg
Source4:        omni-timescaledb.repo
Source5:        RPM-GPG-KEY-omni-timescale
Source6:        omni-doppler.repo
Source7:        RPM-GPG-KEY-omni-doppler

# omni needs packages from EPEL (certbot and its DigitalOcean plugin).
Requires:       epel-release

%description
The dnf repositories omni installs from, and the keys that sign their
packages: the omni repository itself, PostgreSQL 18 from PGDG, TimescaleDB, and
the Doppler CLI. EPEL comes with the epel-release package this one requires.

PGDG is set to priority 1, which makes dnf take PostgreSQL from PGDG even
though EL10's AppStream also ships postgresql18-* packages.

Install it with

  dnf install https://codega-dev.github.io/omni-rpms/omni-release.rpm

then `dnf install omni`.

%prep

%build

%install
install -d %{buildroot}%{_sysconfdir}/yum.repos.d %{buildroot}%{_sysconfdir}/pki/rpm-gpg
install -m 0644 %{SOURCE0} %{buildroot}%{_sysconfdir}/yum.repos.d/omni.repo
install -m 0644 %{SOURCE2} %{buildroot}%{_sysconfdir}/yum.repos.d/omni-pgdg.repo
install -m 0644 %{SOURCE4} %{buildroot}%{_sysconfdir}/yum.repos.d/omni-timescaledb.repo
install -m 0644 %{SOURCE6} %{buildroot}%{_sysconfdir}/yum.repos.d/omni-doppler.repo
install -m 0644 %{SOURCE1} %{buildroot}%{_sysconfdir}/pki/rpm-gpg/RPM-GPG-KEY-omni
install -m 0644 %{SOURCE3} %{buildroot}%{_sysconfdir}/pki/rpm-gpg/RPM-GPG-KEY-omni-pgdg
install -m 0644 %{SOURCE5} %{buildroot}%{_sysconfdir}/pki/rpm-gpg/RPM-GPG-KEY-omni-timescale
install -m 0644 %{SOURCE7} %{buildroot}%{_sysconfdir}/pki/rpm-gpg/RPM-GPG-KEY-omni-doppler

%post
# Trust the omni key at once so its packages verify; dnf imports the vendor
# keys the first time it reads their repositories.
rpm --import %{_sysconfdir}/pki/rpm-gpg/RPM-GPG-KEY-omni 2>/dev/null || :

%files
# noreplace: operator edits (a mirror, a disabled repo) survive upgrades.
%config(noreplace) %{_sysconfdir}/yum.repos.d/omni.repo
%config(noreplace) %{_sysconfdir}/yum.repos.d/omni-pgdg.repo
%config(noreplace) %{_sysconfdir}/yum.repos.d/omni-timescaledb.repo
%config(noreplace) %{_sysconfdir}/yum.repos.d/omni-doppler.repo
%{_sysconfdir}/pki/rpm-gpg/RPM-GPG-KEY-omni
%{_sysconfdir}/pki/rpm-gpg/RPM-GPG-KEY-omni-pgdg
%{_sysconfdir}/pki/rpm-gpg/RPM-GPG-KEY-omni-timescale
%{_sysconfdir}/pki/rpm-gpg/RPM-GPG-KEY-omni-doppler

%changelog
* %(date "+%a %b %d %Y") Build System <build@localhost> - %{version}-%{release}
- Initial package
